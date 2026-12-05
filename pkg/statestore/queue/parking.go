package queue

// computeClaimLatency splits total queue wait into SystemLatencyMS (true
// dispatch lag after capacity opened) and SojournLatencyMS (customer-side
// throttle/concurrency wait while the bucket was parked).
func computeClaimLatency(nowMS, itemAtMS, lastUnparkedAtMS int64) (systemLatencyMS, sojournLatencyMS int64) {
	if lastUnparkedAtMS > 0 && itemAtMS < lastUnparkedAtMS {
		sojournLatencyMS = lastUnparkedAtMS - itemAtMS
		if nowMS > lastUnparkedAtMS {
			systemLatencyMS = nowMS - lastUnparkedAtMS
		}
		return systemLatencyMS, sojournLatencyMS
	}
	if nowMS > itemAtMS {
		systemLatencyMS = nowMS - itemAtMS
	}
	return systemLatencyMS, 0
}

// clampParkWakeAtMS resolves an absolute wakeAtMS clamped to the hard
// MaxParkTTLMS safety ceiling so missed wakeups never strand a bucket.
func clampParkWakeAtMS(nowMS, wakeAtMS, ttlMS, maxParkTTLMS int64) int64 {
	if maxParkTTLMS <= 0 {
		maxParkTTLMS = DefaultMaxParkTTLMS
	}
	maxWake := nowMS + maxParkTTLMS
	target := wakeAtMS
	if target <= 0 {
		if ttlMS <= 0 {
			ttlMS = maxParkTTLMS
		}
		target = nowMS + ttlMS
	}
	if target < nowMS {
		target = nowMS
	}
	if target > maxWake {
		target = maxWake
	}
	return target
}

// WatchdogViolation reports a non-empty due pointer that violated readiness
// invariants (neither ready, nor parked within MaxParkTTLMS, nor fully in-prog).
type WatchdogViolation struct {
	Pointer  PointerKey
	Backlog  int64
	MinAtMS  int64
	Parked   bool
	WakeAtMS int64
	Reason   string
}

// VerifyWatchdogInvariants checks the Non-Empty Pointer Watchdog invariant
// across all 256 stripes (locking one QueueStripe at a time): every pointer
// with BacklogSize > 0 && MinAtMS <= nowMS must be marked ready, parked with
// WakeAtMS <= nowMS + MaxParkTTLMS, or have all due items currently in InProg.
func (t *Table) VerifyWatchdogInvariants(nowMS int64) []WatchdogViolation {
	var violations []WatchdogViolation
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if ps.inProgCount > 0 || ps.provisionalCount != 0 {
				actualProv, _ := t.inProg.ProvisionalStatsForPointer(ptr)
				if ps.provisionalCount != actualProv {
					violations = append(violations, WatchdogViolation{
						Pointer: ptr,
						Backlog: ps.backlog(),
						Parked:  ps.parked,
						Reason:  "provisionalCount mismatch with active provisional leases",
					})
				}
			}
			backlog := ps.backlog()
			if backlog <= 0 {
				continue
			}
			minAt, hasMin := ps.minHotOrColdAtMS()
			if !hasMin || minAt > nowMS {
				continue
			}
			if ps.parked {
				if ps.wakeAtMS > nowMS+t.maxParkTTLMS {
					violations = append(violations, WatchdogViolation{
						Pointer:  ptr,
						Backlog:  backlog,
						MinAtMS:  minAt,
						Parked:   true,
						WakeAtMS: ps.wakeAtMS,
						Reason:   "parked past MaxParkTTLMS",
					})
				}
				continue
			}
			if ps.sequential && ps.inProgCount > 0 {
				// Sequential pointers validly suppress readiness while 1 item is in-progress.
				continue
			}
			if t.scopeCtrl.IsPointerPaused(ptr) {
				// Paused scopes validly suppress readiness until unpaused.
				continue
			}
			if !ps.isReady {
				violations = append(violations, WatchdogViolation{
					Pointer: ptr,
					Backlog: backlog,
					MinAtMS: minAt,
					Parked:  false,
					Reason:  "due non-empty unparked pointer not marked ready",
				})
			}
		}
		st.mu.Unlock()
	}
	return violations
}

// RepairWatchdog runs VerifyWatchdogInvariants and immediately repairs any
// stranded pointers by clamping park deadlines or re-emitting OnPointerReady.
func (t *Table) RepairWatchdog(nowMS int64) []WatchdogViolation {
	var violations []WatchdogViolation
	var notifyReady []ReadyEvent
	for i := range t.stripes {
		st := &t.stripes[i]
		st.mu.Lock()
		for ptr, ps := range st.ptrs {
			if ps.inProgCount > 0 || ps.provisionalCount != 0 {
				actualProv, _ := t.inProg.ProvisionalStatsForPointer(ptr)
				if ps.provisionalCount != actualProv {
					violations = append(violations, WatchdogViolation{
						Pointer: ptr,
						Backlog: ps.backlog(),
						Parked:  ps.parked,
						Reason:  "provisionalCount mismatch with active provisional leases",
					})
				}
			}
			backlog := ps.backlog()
			if backlog <= 0 {
				continue
			}
			minAt, hasMin := ps.minHotOrColdAtMS()
			if !hasMin || minAt > nowMS {
				continue
			}
			if ps.parked {
				if ps.wakeAtMS > nowMS+t.maxParkTTLMS {
					violations = append(violations, WatchdogViolation{
						Pointer:  ptr,
						Backlog:  backlog,
						MinAtMS:  minAt,
						Parked:   true,
						WakeAtMS: ps.wakeAtMS,
						Reason:   "parked past MaxParkTTLMS",
					})
					ps.wakeAtMS = nowMS + t.maxParkTTLMS
					t.l0.SetParked(ptr, ps.wakeAtMS)
				}
				continue
			}
			if ps.sequential && ps.inProgCount > 0 {
				// Sequential pointers validly suppress readiness while 1 item is in-progress.
				continue
			}
			if t.scopeCtrl.IsPointerPaused(ptr) {
				// Paused scopes validly suppress readiness until unpaused.
				continue
			}
			if !ps.isReady {
				violations = append(violations, WatchdogViolation{
					Pointer: ptr,
					Backlog: backlog,
					MinAtMS: minAt,
					Parked:  false,
					Reason:  "due non-empty unparked pointer not marked ready",
				})
				ps.isReady = true
				ps.lastReadyMinAt = minAt
				ps.lastReadyAwaiting = ps.provisionalCount > 0
				ps.lastReadyHoldUntilMS = ps.provisionalHoldUntilMS
				t.readyPointerCount.Add(1)
				notifyReady = append(notifyReady, ReadyEvent{
					Kind:             ReadyEventReady,
					Pointer:          ptr,
					MinAtMS:          minAt,
					Count:            backlog,
					Priority:         t.scopeCtrl.ResolvePriority(ptr),
					ProvisionalCount: ps.provisionalCount,
					AwaitingConfirm:  ps.provisionalCount > 0,
					HoldUntilMS:      ps.provisionalHoldUntilMS,
				})
			}
		}
		st.mu.Unlock()
	}
	t.emitEvents(notifyReady)
	return violations
}

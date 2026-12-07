package storemetrics

import (
	"sync"
	"sync/atomic"
	"time"
)

const defaultWarnInterval = 5 * time.Second

// WarnLimiter rate-limits repetitive failure warnings using a caller-supplied
// monotonic clock so production and deterministic simulation behave identically.
//
// The happy path (Succeed when not currently failing) is lock-free and
// zero-allocation. A zero-value WarnLimiter is ready to use with a 5s interval.
type WarnLimiter struct {
	failing atomic.Bool

	mu          sync.Mutex
	interval    time.Duration
	lastLogMono time.Duration
	hasLogged   bool
	consecutive int64
	suppressed  int64
	lastErr     string
	lastErrAt   time.Time
}

// NewWarnLimiter returns a WarnLimiter that permits at most one warning log per
// interval during a continuous failure streak. Non-positive intervals default
// to 5 seconds.
func NewWarnLimiter(interval time.Duration) *WarnLimiter {
	if interval <= 0 {
		interval = defaultWarnInterval
	}
	return &WarnLimiter{interval: interval}
}

// Fail records a failure at monotonic instant nowMono and wall-clock time
// nowWall. It returns shouldLog=true immediately on the first failure of a
// streak or whenever at least interval has elapsed since the previous emitted
// warning; when shouldLog is true, suppressed reports how many failures were
// suppressed since the last emitted warning and resets the suppressed counter.
func (w *WarnLimiter) Fail(nowMono time.Duration, nowWall time.Time, err error) (shouldLog bool, consecutive int64, suppressed int64) {
	errStr := ""
	if err != nil {
		errStr = err.Error()
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	interval := w.interval
	if interval <= 0 {
		interval = defaultWarnInterval
	}

	w.consecutive++
	w.lastErr = errStr
	w.lastErrAt = nowWall
	w.failing.Store(true)

	if !w.hasLogged || nowMono-w.lastLogMono >= interval {
		sup := w.suppressed
		w.suppressed = 0
		w.lastLogMono = nowMono
		w.hasLogged = true
		return true, w.consecutive, sup
	}

	w.suppressed++
	return false, w.consecutive, w.suppressed
}

// Succeed marks the operation healthy. When transitioning out of a failure
// streak, it resets streak state and returns recovered=true along with the
// prior consecutive failure count and any warnings suppressed since the last
// emitted warning. When already healthy, Succeed is lock-free and allocates
// nothing.
func (w *WarnLimiter) Succeed() (recovered bool, prevConsecutive int64, suppressed int64) {
	if !w.failing.Load() {
		return false, 0, 0
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.consecutive == 0 {
		w.failing.Store(false)
		return false, 0, 0
	}

	prevConsecutive = w.consecutive
	suppressed = w.suppressed
	w.consecutive = 0
	w.suppressed = 0
	w.hasLogged = false
	w.failing.Store(false)
	return true, prevConsecutive, suppressed
}

// Snapshot returns the current consecutive failure count, the most recent error
// message, and its wall-clock timestamp in Unix milliseconds (0 if no error has
// been recorded).
func (w *WarnLimiter) Snapshot() (consecutive int64, lastErr string, lastErrAt int64) {
	w.mu.Lock()
	defer w.mu.Unlock()

	var ts int64
	if !w.lastErrAt.IsZero() {
		ts = w.lastErrAt.UnixMilli()
	}
	return w.consecutive, w.lastErr, ts
}

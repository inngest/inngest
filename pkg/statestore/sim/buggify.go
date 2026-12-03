package sim

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/statestore/sys"
)

const (
	defaultBuggifyYieldProb = 0.25
	defaultBuggifyDelayProb = 0.25
)

var (
	buggifyEnabled atomic.Bool
	buggifyMu      sync.Mutex
	buggifyRNG     *Rand
	buggifyPoints  map[string]*Rand
)

// BuggifyEnabled reports whether deterministic fault injection is active.
// Uses a single atomic load so disabled production paths pay near-zero overhead.
func BuggifyEnabled() bool {
	return buggifyEnabled.Load()
}

// EnableBuggify activates deterministic fault injection seeded by seed and
// returns a cleanup function that calls DisableBuggify. Calling EnableBuggify
// again resets all per-point PRNG streams to the new seed.
func EnableBuggify(seed uint64) func() {
	buggifyMu.Lock()
	buggifyRNG = NewRand(seed)
	buggifyPoints = make(map[string]*Rand)
	buggifyEnabled.Store(true)
	buggifyMu.Unlock()
	return DisableBuggify
}

// DisableBuggify deactivates deterministic fault injection and releases the
// seeded PRNG state.
func DisableBuggify() {
	buggifyEnabled.Store(false)
	buggifyMu.Lock()
	buggifyRNG = nil
	buggifyPoints = nil
	buggifyMu.Unlock()
}

func buggifyPointRandLocked(point string) *Rand {
	if buggifyRNG == nil {
		return nil
	}
	r := buggifyPoints[point]
	if r == nil {
		r = buggifyRNG.Derive(point)
		buggifyPoints[point] = r
	}
	return r
}

// BuggifyHit returns true with probability prob when buggify is enabled,
// drawing from a deterministic per-point stream derived from the active seed.
// Always returns false immediately when buggify is disabled.
func BuggifyHit(point string, prob float64) bool {
	if !buggifyEnabled.Load() {
		return false
	}
	buggifyMu.Lock()
	defer buggifyMu.Unlock()
	if !buggifyEnabled.Load() {
		return false
	}
	r := buggifyPointRandLocked(point)
	if r == nil {
		return false
	}
	return r.Chance(prob)
}

// BuggifyYield probabilistically yields the current goroutine via
// runtime.Gosched() when buggify is enabled to expose concurrency interleavings.
func BuggifyYield(point string) {
	if !buggifyEnabled.Load() {
		return
	}
	if BuggifyHit(point, defaultBuggifyYieldProb) {
		runtime.Gosched()
	}
}

// BuggifyDelay probabilistically injects a bounded delay up to maxDelay when
// buggify is enabled. For real clocks it waits on clk.AfterFunc; for simulated
// or nil clocks it yields the goroutine without blocking on virtual clock
// advancement (preventing deadlocks in synchronous simulation steps).
func BuggifyDelay(clk sys.Clock, point string, maxDelay time.Duration) {
	if !buggifyEnabled.Load() || maxDelay <= 0 {
		return
	}
	buggifyMu.Lock()
	if !buggifyEnabled.Load() {
		buggifyMu.Unlock()
		return
	}
	r := buggifyPointRandLocked(point)
	if r == nil || !r.Chance(defaultBuggifyDelayProb) {
		buggifyMu.Unlock()
		return
	}
	d := r.DurationRange(time.Nanosecond, maxDelay)
	buggifyMu.Unlock()

	if _, isReal := clk.(*sys.RealClock); isReal {
		ch := make(chan struct{})
		clk.AfterFunc(d, func() { close(ch) })
		<-ch
		return
	}
	runtime.Gosched()
}

// BuggifyShouldCancel deterministically decides with probability prob whether
// to inject a cancellation fault at point when buggify is enabled.
func BuggifyShouldCancel(point string, prob float64) bool {
	return BuggifyHit(point, prob)
}

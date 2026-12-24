package sim

import (
	"runtime"
	"sync"
	"sync/atomic"
)

const defaultBuggifyYieldProb = 0.25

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

var pointHook atomic.Pointer[func(point string)]

// SetPointHook makes BuggifyYield call fn with the name of each point that it
// reaches.  a test uses it to run work at one exact place inside an
// operation.  nil removes the hook.
func SetPointHook(fn func(point string)) {
	if fn == nil {
		pointHook.Store(nil)
		return
	}
	pointHook.Store(&fn)
}

// PointHookActive reports whether a test point hook is currently installed via
// SetPointHook.
func PointHookActive() bool {
	return pointHook.Load() != nil
}

// BuggifyYield probabilistically yields the current goroutine via
// runtime.Gosched() when buggify is enabled to expose concurrency interleavings.
func BuggifyYield(point string) {
	if fn := pointHook.Load(); fn != nil {
		(*fn)(point)
	}
	if !buggifyEnabled.Load() {
		return
	}
	if BuggifyHit(point, defaultBuggifyYieldProb) {
		runtime.Gosched()
	}
}

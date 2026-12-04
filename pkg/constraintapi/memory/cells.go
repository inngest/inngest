package memory

import (
	"math"
	"sync/atomic"
)

// deadCell marks a counter that housekeeping removed from its map at zero.
// any operation that sees it must look the key up again.  a live counter is
// never negative, so any value below deadThreshold is the sentinel plus a
// small transient add.
const (
	deadCell      int64 = math.MinInt64 / 2
	deadThreshold int64 = math.MinInt64 / 4
)

func isDead(v int64) bool {
	return v < deadThreshold
}

// semaphoreCell is one usage or capacity counter.  concurrency in progress
// counts, semaphore usage and semaphore capacity all use it.
type semaphoreCell struct {
	v atomic.Int64
}

// load returns the counter.  ok is false when the cell is dead.
func (c *semaphoreCell) load() (v int64, ok bool) {
	v = c.v.Load()
	if isDead(v) {
		return 0, false
	}
	return v, true
}

// take fits as many of q units of weight w under capacity as the counter
// allows, returning how many fit and the counter value once this take is
// accounted.  a CAS loop ensures the counter never transiently overshoots
// capacity and cannot be driven negative by a concurrent giveApplied.  ok is
// false when the cell is dead and nothing changed.
func (c *semaphoreCell) take(capacity, w int64, q int) (fit int, after int64, ok bool) {
	if q <= 0 {
		v := c.v.Load()
		return 0, v, !isDead(v)
	}
	for {
		old := c.v.Load()
		if isDead(old) {
			return 0, 0, false
		}
		fit = 0
		if avail := capacity - old; avail >= w {
			if n := avail / w; n > int64(q) {
				fit = q
			} else {
				fit = int(n)
			}
		}
		if fit == 0 {
			return 0, old, true
		}
		next := old + w*int64(fit)
		if c.v.CompareAndSwap(old, next) {
			return fit, next, true
		}
	}
}

// give subtracts w and clamps at zero.  a CAS loop, not Add and fix up,
// because two concurrent double releases fixing up would leave the counter
// at +1.  ok is false when the cell is dead and nothing changed.
func (c *semaphoreCell) give(w int64) (v int64, ok bool) {
	v, _, ok = c.giveApplied(w)
	return v, ok
}

// giveApplied is give that also returns how much it subtracted, which is
// less than w when the counter was clamped at zero.
func (c *semaphoreCell) giveApplied(w int64) (v int64, applied int64, ok bool) {
	for {
		old := c.v.Load()
		if isDead(old) {
			return 0, 0, false
		}
		next := old - w
		if next < 0 {
			next = 0
		}
		if c.v.CompareAndSwap(old, next) {
			return next, old - next, true
		}
	}
}

// add adds delta with no clamp and no capacity check.  a follower applies
// replicated changes with it.  records from different log buffers reach a
// follower in a different order than the primary made them, so the counter
// can be below zero for a moment, and every change must be a plain add for
// the sum to come out the same.  ok is false when the cell is dead and
// nothing changed.
func (c *semaphoreCell) add(delta int64) (ok bool) {
	after := c.v.Add(delta)
	if isDead(after - delta) {
		c.v.Add(-delta)
		return false
	}
	return true
}

// set stores v.  ok is false when the cell is dead and nothing changed.
func (c *semaphoreCell) set(v int64) (ok bool) {
	for {
		old := c.v.Load()
		if isDead(old) {
			return false
		}
		if c.v.CompareAndSwap(old, v) {
			return true
		}
	}
}

// adjust adds delta and clamps at zero, returning the new value.  ok is false
// when the cell is dead and nothing changed.
func (c *semaphoreCell) adjust(delta int64) (v int64, ok bool) {
	for {
		old := c.v.Load()
		if isDead(old) {
			return 0, false
		}
		next := old + delta
		if next < 0 {
			next = 0
		}
		if c.v.CompareAndSwap(old, next) {
			return next, true
		}
	}
}

// kill turns a zero counter into the dead sentinel so it can be dropped from
// its map.  returns false when the counter is not zero.
func (c *semaphoreCell) kill() bool {
	return c.v.CompareAndSwap(0, deadCell)
}

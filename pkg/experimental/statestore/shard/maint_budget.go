package shard

import (
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

var defaultMaintClock = sys.NewRealClock()

// MaintBudget bounds a single maintenance pass by both processed item count and
// elapsed monotonic duration.  A zero or negative MaxItems or MaxDuration
// disables that respective cap.
//
// Call Start() (or construct via StartMaintBudget) before entering the loop and
// check Exceeded(items) between items.
type MaintBudget struct {
	MaxItems    int
	MaxDuration time.Duration
	Clock       sys.Clock

	started bool
	start   time.Duration
}

// StartMaintBudget constructs a MaintBudget and immediately captures its start
// timestamp from clk (defaulting to a shared real clock when MaxDuration > 0
// and clk is nil).
func StartMaintBudget(maxItems int, maxDuration time.Duration, clk sys.Clock) MaintBudget {
	b := MaintBudget{
		MaxItems:    maxItems,
		MaxDuration: maxDuration,
		Clock:       clk,
	}
	b.Start()
	return b
}

// Start records the monotonic start timestamp when MaxDuration > 0.
func (b *MaintBudget) Start() {
	if b.MaxDuration <= 0 {
		b.started = false
		return
	}
	if b.Clock == nil {
		b.Clock = defaultMaintClock
	}
	b.start = b.Clock.MonoNow()
	b.started = true
}

// Elapsed returns the monotonic time elapsed since Start, or 0 if the budget
// has not started or has no duration cap.
func (b *MaintBudget) Elapsed() time.Duration {
	if !b.started || b.Clock == nil {
		return 0
	}
	d := b.Clock.MonoNow() - b.start
	if d < 0 {
		return 0
	}
	return d
}

// Exceeded reports whether either MaxItems or MaxDuration has been reached.
// If Start was not called beforehand and MaxDuration > 0, the first Exceeded
// call lazily initializes the start timestamp.
func (b *MaintBudget) Exceeded(items int) bool {
	if b.MaxItems > 0 && items >= b.MaxItems {
		return true
	}
	if b.MaxDuration > 0 {
		if !b.started {
			b.Start()
			return false
		}
		return b.Elapsed() >= b.MaxDuration
	}
	return false
}

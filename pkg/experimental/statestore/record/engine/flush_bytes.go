package engine

import "sync/atomic"

type flushByteCounters struct {
	age, pressure, walBudget, restart, other atomic.Uint64
}

// ColdFlushBytes counts bytes in run pages synced by each flush path.
// it includes manifest, delta and jumbo writes so a small update that
// rewrites a large run shows its full cost.
type ColdFlushBytes struct {
	Age, Pressure, WALBudget, Restart, Other uint64
}

// ColdFlushBytes excludes defrag, tombstones and standard block metadata.
// the cold store I/O counters include those writes.
func (e *Engine) ColdFlushBytes() ColdFlushBytes {
	return ColdFlushBytes{
		Age:       e.flushBytes.age.Load(),
		Pressure:  e.flushBytes.pressure.Load(),
		WALBudget: e.flushBytes.walBudget.Load(),
		Restart:   e.flushBytes.restart.Load(),
		Other:     e.flushBytes.other.Load(),
	}
}

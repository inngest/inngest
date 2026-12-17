package engine

import (
	"errors"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
)

const (
	defragNormal uint32 = iota
	defragPressure
	defragCritical
)

// SetDefragDiskSpace uses the data volume probe.  a separate WAL
// volume can have plenty of space when the cold files fill the disk.
func (e *Engine) SetDefragDiskSpace(free, total uint64) {
	if e.defragKick == nil {
		return
	}
	level := defragNormal
	if total > 0 {
		fraction := float64(free) / float64(total)
		switch {
		case fraction <= 0.20:
			level = defragCritical
		case fraction <= 0.30:
			level = defragPressure
		}
	}
	if e.defragPressure.Swap(level) < level {
		e.kickDefrag()
	}
}

func (e *Engine) kickDefrag() {
	select {
	case e.defragKick <- struct{}{}:
	default:
	}
}

type defragBudget struct {
	attempts  int
	copyBytes int64
	duration  time.Duration
	pause     time.Duration
}

func defragLimits(pressure uint32, backlog int) defragBudget {
	// every retired file needs two syncs even when no record moves.
	// limit both file operations and copied bytes between WAL flushes.
	switch {
	case pressure == defragCritical:
		return defragBudget{64, 16 << 20, 100 * time.Millisecond, time.Millisecond}
	case pressure == defragPressure || backlog >= 16:
		return defragBudget{32, 8 << 20, 50 * time.Millisecond, 2 * time.Millisecond}
	default:
		return defragBudget{16, 4 << 20, 25 * time.Millisecond, 10 * time.Millisecond}
	}
}

type defragWorker struct {
	batch   cold.DefragBatch
	yielded bool
}

// run returns the delay before the next hint can start a pass.
// only the maintenance loop owns the batch.  each block releases the
// lifecycle lock so a snapshot install can start between blocks.
func (d *defragWorker) run(e *Engine) time.Duration {
	const idle = 50 * time.Millisecond
	const retry = 250 * time.Millisecond
	const maxTombstones = cold.MaxTombstonesPerPage * cold.BlockPages / 2
	// serve a queued flush before starting a file.  yield once so
	// repeated flush requests cannot stop reclaim indefinitely.
	if !d.yielded && (len(e.maintKick) != 0 || len(e.walBudgetKick) != 0) {
		d.yielded = true
		e.kickDefrag()
		return time.Millisecond
	}
	d.yielded = false
	start := e.clock.MonoNow()
	pressure := e.defragPressure.Load()
	var budget defragBudget
	var copied int64
	var preserved int
	var progress bool
	for attempted := 1; ; attempted++ {
		if e.isClosing() || e.maintStopSignaled() || e.isFenced() ||
			e.persistencePaused() || e.isWipingOrInstalling() || e.UnhealthyError() != nil {
			d.batch.Reset()
			return retry
		}
		res, err := e.defragStep(&d.batch)
		copied += d.batch.CopiedBytes()
		switch {
		case errors.Is(err, cold.ErrNoEligibleBlock):
			if d.batch.Remaining() == 0 {
				return idle
			}
			// pinned files and deferred tombstones leave the candidate
			// list.  keep the normal pass limits for the remaining files.
			progress = true
		case errors.Is(err, cold.ErrDefragAborted):
			if pause := d.batch.AbortDelay(); pause > 0 {
				if d.batch.Remaining() == 0 {
					return max(retry, pause)
				}
				e.kickDefrag()
				return pause
			}
		case err != nil:
			e.reportMaintErr(MaintStageDefrag, err)
			d.batch.Reset()
			return retry
		case res.BlockID == 0:
			d.batch.Reset()
			return retry
		default:
			// a block with no live records can still fill another file
			// with tombstones.  limit that work separately from copies.
			preserved += res.TombstonesPreserved
			progress = true
		}

		if d.batch.Remaining() == 0 {
			if !progress {
				return retry
			}
			return idle
		}
		if attempted == 1 {
			budget = defragLimits(pressure, d.batch.Remaining()+1)
		}
		if attempted >= budget.attempts || copied >= budget.copyBytes || preserved >= maxTombstones ||
			e.clock.MonoNow()-start >= budget.duration ||
			len(e.maintKick) != 0 || len(e.walBudgetKick) != 0 {
			e.kickDefrag()
			if !progress {
				return retry
			}
			return budget.pause
		}
	}
}

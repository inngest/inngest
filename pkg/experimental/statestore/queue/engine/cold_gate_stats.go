package engine

import (
	"sync"
	"sync/atomic"
	"time"
)

// ColdGatePhase names one use of Table.coldGateMu.  claims that need cold
// items wait for this lock, so a long phase shows as ClaimWork latency.
type ColdGatePhase uint8

const (
	// ColdGateWaitRefill is the time a refill waits to lock coldGateMu.
	ColdGateWaitRefill ColdGatePhase = iota
	// ColdGateWaitCheckpoint is the time a checkpoint waits to lock coldGateMu.
	ColdGateWaitCheckpoint
	// ColdGatePrepare covers evictions and pending cold drops.
	ColdGatePrepare
	// ColdGateHydrate loads pointer counts from the cold index.  the checkpoint
	// needs them for pointers that got items while evicted.
	ColdGateHydrate
	// ColdGateCapture copies the table state into the checkpoint.
	ColdGateCapture
	// ColdGateColdFlush writes cold blocks to disk before the checkpoint.
	ColdGateColdFlush
	// ColdGateIndexFlush writes the cold index to disk before the checkpoint.
	ColdGateIndexFlush
	// ColdGateEncode converts the copied state to checkpoint bytes and cuts
	// the checkpoint in the cold store.
	ColdGateEncode
	// ColdGateWrite writes and syncs the checkpoint blocks.  coldGateMu is
	// unlocked during the write unless a snapshot pin locks it.
	ColdGateWrite
	// ColdGateCheckpoint is the time one checkpoint keeps the lock to cut.
	ColdGateCheckpoint
	// ColdGateCommit is the time one checkpoint keeps the lock after the write.
	ColdGateCommit
	// ColdGateRecycle is the time one checkpoint recycles the cold blocks that
	// it freed.  coldGateMu is unlocked during it.
	ColdGateRecycle
	// ColdGateIndexDelete is the time one batch of index deletes runs.
	// coldGateMu is unlocked during the cold index delete I/O.
	ColdGateIndexDelete
	// ColdGateMaintain is the full time one MaintainCold pass keeps the lock.
	ColdGateMaintain

	numColdGatePhases
)

// ColdGatePhases lists every phase in ColdGateStats.Phases.
var ColdGatePhases = func() []ColdGatePhase {
	out := make([]ColdGatePhase, numColdGatePhases)
	for i := range out {
		out[i] = ColdGatePhase(i)
	}
	return out
}()

// String returns the metric label of the phase.
func (p ColdGatePhase) String() string {
	switch p {
	case ColdGateWaitRefill:
		return "wait_refill"
	case ColdGateWaitCheckpoint:
		return "wait_checkpoint"
	case ColdGatePrepare:
		return "prepare"
	case ColdGateHydrate:
		return "hydrate"
	case ColdGateCapture:
		return "capture"
	case ColdGateColdFlush:
		return "cold_flush"
	case ColdGateIndexFlush:
		return "index_flush"
	case ColdGateEncode:
		return "encode"
	case ColdGateWrite:
		return "write"
	case ColdGateCheckpoint:
		return "checkpoint"
	case ColdGateCommit:
		return "commit"
	case ColdGateRecycle:
		return "recycle"
	case ColdGateIndexDelete:
		return "index_delete"
	case ColdGateMaintain:
		return "maintain"
	default:
		return "unknown"
	}
}

// coldGateMaxWindow limits how long ColdGatePhaseStats.RecentMax keeps a slow
// observation.  without a window, one stall at startup hides later changes.
const coldGateMaxWindow = time.Minute

// ColdGatePhaseStats contains the observations of one phase since the table
// opened.  RecentMax covers the last one to two minutes.
type ColdGatePhaseStats struct {
	Count     uint64
	Total     time.Duration
	RecentMax time.Duration
}

// ColdGateStats reports the use of coldGateMu and the index deletes that wait
// for a checkpoint.
type ColdGateStats struct {
	Phases [numColdGatePhases]ColdGatePhaseStats

	// PendingIndexDeleteKeys and PendingIndexDeleteBytes describe deletes that
	// still use memory.  while deletes are pending, tombstone GC is capped by
	// ckptTombSafeLSN (and blocked until a checkpoint sets it).
	PendingIndexDeleteKeys  int64
	PendingIndexDeleteBytes int64
	// OldestPendingIndexDeleteEpoch is 0 when no delete is pending.
	OldestPendingIndexDeleteEpoch uint64
	CommittedSpillEpoch           uint64
	IndexKeysRetired              uint64
	IndexKeysDeleted              uint64
	// IndexDeleteBudgetExhausted counts passes that stopped with deletes left.
	IndexDeleteBudgetExhausted uint64
	// SinceTombstoneGC is the time since GCTombstones last ran to completion,
	// or since the table opened if it never ran.
	SinceTombstoneGC time.Duration
}

type coldGatePhaseRecorder struct {
	mu          sync.Mutex
	count       uint64
	total       time.Duration
	windowStart time.Duration
	curMax      time.Duration
	prevMax     time.Duration
}

func (r *coldGatePhaseRecorder) rotateLocked(now time.Duration) {
	age := now - r.windowStart
	if age < coldGateMaxWindow {
		return
	}
	r.prevMax = r.curMax
	if age >= 2*coldGateMaxWindow {
		r.prevMax = 0
	}
	r.curMax = 0
	r.windowStart = now
}

// coldGateRecorder uses its own leaf locks, so ColdGateStats never waits for
// the checkpoint that it measures.
type coldGateRecorder struct {
	phases [numColdGatePhases]coldGatePhaseRecorder

	pendingKeys     atomic.Int64
	pendingBytes    atomic.Int64
	oldestEpoch     atomic.Uint64
	keysRetired     atomic.Uint64
	keysDeleted     atomic.Uint64
	budgetExhausted atomic.Uint64
	lastTombGC      atomic.Int64 // clock.MonoNow of the last completed GCTombstones
}

// observeColdGate records the time from start until now and returns now, so
// consecutive phases can share one clock read.
func (t *Table) observeColdGate(phase ColdGatePhase, start time.Duration) time.Duration {
	now := t.clock.MonoNow()
	t.observeColdGateDurationAt(phase, now, max(0, now-start))
	return now
}

// observeColdGateDuration records an explicit duration d for phase at the
// current clock timestamp and returns that timestamp.
func (t *Table) observeColdGateDuration(phase ColdGatePhase, d time.Duration) time.Duration {
	now := t.clock.MonoNow()
	t.observeColdGateDurationAt(phase, now, max(0, d))
	return now
}

func (t *Table) observeColdGateDurationAt(phase ColdGatePhase, now, d time.Duration) {
	r := &t.coldGate.phases[phase]
	r.mu.Lock()
	r.rotateLocked(now)
	r.count++
	r.total += d
	r.curMax = max(r.curMax, d)
	r.mu.Unlock()
}

// ColdGateStats returns the current counters without locking coldGateMu.
func (t *Table) ColdGateStats() ColdGateStats {
	now := t.clock.MonoNow()
	out := ColdGateStats{
		PendingIndexDeleteKeys:        t.coldGate.pendingKeys.Load(),
		PendingIndexDeleteBytes:       t.coldGate.pendingBytes.Load(),
		OldestPendingIndexDeleteEpoch: t.coldGate.oldestEpoch.Load(),
		CommittedSpillEpoch:           t.committedSpillEpoch.Load(),
		IndexKeysRetired:              t.coldGate.keysRetired.Load(),
		IndexKeysDeleted:              t.coldGate.keysDeleted.Load(),
		IndexDeleteBudgetExhausted:    t.coldGate.budgetExhausted.Load(),
		SinceTombstoneGC:              max(0, now-time.Duration(t.coldGate.lastTombGC.Load())),
	}
	for i := range t.coldGate.phases {
		r := &t.coldGate.phases[i]
		r.mu.Lock()
		r.rotateLocked(now)
		out.Phases[i] = ColdGatePhaseStats{
			Count:     r.count,
			Total:     r.total,
			RecentMax: max(r.curMax, r.prevMax),
		}
		r.mu.Unlock()
	}
	return out
}

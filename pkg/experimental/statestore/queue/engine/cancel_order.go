package engine

import (
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// stagedCancel keeps the target until apply publishes the cancellation.  apply
// takes records out of the overlay before it installs their tombstones.
type stagedCancel struct {
	lsn            uint64
	op             Op
	key            [16]byte
	startMS, endMS int64
}

func (t *Table) rememberCancelLocked(lsn uint64, m *Mutation) {
	c := stagedCancel{lsn: lsn, op: m.Op}
	switch m.Op {
	case OpCancelItem:
		c.key = m.ItemIDHash
	case OpCancelGroup:
		c.key = m.GroupID
	case OpCancelPointer:
		c.key = m.Pointer.PointerHash()
	case OpBulkCancel:
		c.key = m.GroupScope
		c.startMS, c.endMS = m.StartMS, m.EndMS
	default:
		return
	}
	t.pendingCancels = append(t.pendingCancels, c)
	t.pendingCancelN.Store(int64(len(t.pendingCancels)))
}

// pruneCancelsLocked removes applied cancels.  only apply calls it, under
// omu.  a stager that pruned a copy it read earlier could drop a cancel that
// a hook added after its read.
func (t *Table) pruneCancelsLocked() {
	if len(t.pendingCancels) == 0 {
		return
	}
	applied := t.appliedLSN.Load()
	for len(t.pendingCancels) > 0 && t.pendingCancels[0].lsn <= applied {
		if len(t.pendingCancels) == 1 {
			t.pendingCancels = t.pendingCancels[:0]
			break
		}
		t.pendingCancels = t.pendingCancels[1:]
	}
	t.pendingCancelN.Store(int64(len(t.pendingCancels)))
}

// pendingCancelLocked reports whether a cancel above applied matches m.  a
// cancel at or below applied already has its tombstone.  the caller locks
// omu and reads applied under it.
func (t *Table) pendingCancelLocked(m *Mutation, from *InProgEntry, applied uint64) bool {
	if len(t.pendingCancels) == 0 {
		return false
	}
	ptr := m.Pointer.PointerHash()
	for i := range t.pendingCancels {
		c := &t.pendingCancels[i]
		if c.lsn <= applied {
			continue
		}
		switch c.op {
		case OpCancelGroup:
			if from == nil && m.GroupID == c.key {
				return true
			}
		case OpCancelItem:
			if from == nil && m.ItemIDHash == c.key {
				return true
			}
		case OpCancelPointer:
			if ptr == c.key {
				return true
			}
		case OpBulkCancel:
			if from != nil && from.Pointer.Scope.L4 != m.Pointer.Scope.L4 && c.key == m.Pointer.Scope.L4 {
				ts := coldqueue.GroupTimestampMS(from.GroupID)
				if ts >= c.startMS && ts <= c.endMS {
					return true
				}
			}
		}
	}
	return false
}

// stageCancel records the target in WAL order.  a later record can commit
// only if this cancellation commits too.  qmu is write-locked, so no Enqueue
// or Move can read pendingCancels between this stage and its hook.
func (t *Table) stageCancel(rec *overlayRec, m *Mutation) (Staged, error) {
	t.qmu.Lock()
	defer t.qmu.Unlock()
	return t.stageOrderedWithAdmission(rec, true, m)
}

// pendingCancelsHit reports whether a cancel that is not applied yet matches
// m.  the caller read-locks qmu, so every cancel is in pendingCancels or
// applied.  it reads pendingCancels before the caller checks tombstones,
// because apply installs the tombstone of a cancel before it prunes it.
func (t *Table) pendingCancelsHit(m *Mutation, from *InProgEntry) bool {
	if t.pendingCancelN.Load() == 0 {
		return false
	}
	t.omu.Lock()
	hit := t.pendingCancelLocked(m, from, t.appliedLSN.Load())
	t.omu.Unlock()
	return hit
}

// stageEnqueues checks the whole successor set in WAL order.  replicas can
// collect tombstones at different times so each record carries the decision.
// When tombEpoch != 0 and matches t.tombstones.CancelEpoch() after the
// pendingCancels read, the caller already checked blocksEnqueue after sampling
// tombEpoch so the tombstone re-scan can be skipped safely.
func (t *Table) stageEnqueues(rec *overlayRec, enqueues []Mutation, offset int, tombEpoch uint64) (Staged, error) {
	sim.BuggifyYield("queue.enqueue.before_stage")
	t.qmu.RLock()
	defer t.qmu.RUnlock()
	through := t.lastLSN.Load()
	off := offset
	for i := range enqueues {
		m := &enqueues[i]
		patchEnqueueDecision(rec.payload, off, through, t.pendingCancelsHit(m, nil))
		if i+1 < len(enqueues) {
			off += mutationWireLen(m)
		}
	}
	if tombEpoch == 0 || t.tombstones.CancelEpoch() != tombEpoch {
		for i := range enqueues {
			if t.tombstones.blocksEnqueue(&enqueues[i]) {
				rec.pendingEnq.finishStage(unassignedPendingLSN)
				rec.refs = 1
				t.releaseOverlayRec(rec)
				return Staged{}, queue.ErrCanceled
			}
		}
	}
	// CommitLease with 0 successors is a pure ack and bypasses admission;
	// Enqueue and CommitLease with >= 1 successor are growth writes (gated).
	return t.stageOrderedWithAdmission(rec, len(enqueues) == 0, nil)
}

// stageMove checks the destination while the lease still belongs to the
// source pointer.  the source cancellation check runs again during apply.
func (t *Table) stageMove(rec *overlayRec, m *Mutation, from *InProgEntry, bypassAdmission bool) (Staged, error) {
	sim.BuggifyYield("queue.move.before_stage")
	t.qmu.RLock()
	defer t.qmu.RUnlock()
	drop := t.pendingCancelsHit(m, from) || t.tombstones.blocksMove(from, m.Pointer)
	patchMoveDecision(rec.payload, t.lastLSN.Load(), drop)
	return t.stageOrderedWithAdmission(rec, bypassAdmission, nil)
}

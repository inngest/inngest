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
	t.pruneCancelsLocked()
	t.pendingCancels = append(t.pendingCancels, c)
}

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
}

func (t *Table) pendingCancelLocked(m *Mutation, from *InProgEntry) bool {
	if len(t.pendingCancels) == 0 {
		return false
	}
	ptr := m.Pointer.PointerHash()
	for i := range t.pendingCancels {
		c := &t.pendingCancels[i]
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
// only if this cancellation commits too.
func (t *Table) stageCancel(rec *overlayRec, m *Mutation) (Staged, error) {
	t.qmu.Lock()
	defer t.qmu.Unlock()
	s, err := t.stageOrderedWithAdmission(rec, true)
	if err == nil {
		t.rememberCancelLocked(s.LSN, m)
	}
	return s, err
}

// stageEnqueues checks the whole successor set in WAL order.  replicas can
// collect tombstones at different times so each record carries the decision.
// When tombEpoch != 0 and matches t.tombstones.CancelEpoch() under qmu, the
// caller already checked blocksEnqueue after sampling tombEpoch so the
// tombstone re-scan can be skipped safely.
func (t *Table) stageEnqueues(rec *overlayRec, enqueues []Mutation, offset int, tombEpoch uint64) (Staged, error) {
	sim.BuggifyYield("queue.enqueue.before_stage")
	t.qmu.Lock()
	defer t.qmu.Unlock()
	t.pruneCancelsLocked()
	through := t.lastLSN.Load()
	recheckTombs := tombEpoch == 0 || t.tombstones.CancelEpoch() != tombEpoch
	hasPendingCancels := len(t.pendingCancels) > 0
	for i := range enqueues {
		m := &enqueues[i]
		if recheckTombs && t.tombstones.blocksEnqueue(m) {
			rec.pendingEnq.finishStage(unassignedPendingLSN)
			rec.refs = 1
			t.releaseOverlayRec(rec)
			return Staged{}, queue.ErrCanceled
		}
		var drop bool
		if hasPendingCancels {
			drop = t.pendingCancelLocked(m, nil)
		}
		patchEnqueueDecision(rec.payload, offset, through, drop)
		if i+1 < len(enqueues) {
			offset += mutationWireLen(m)
		}
	}
	// CommitLease with 0 successors is a pure ack and bypasses admission;
	// Enqueue and CommitLease with >= 1 successor are growth writes (gated).
	return t.stageOrderedWithAdmission(rec, len(enqueues) == 0)
}

// stageMove checks the destination while the lease still belongs to the
// source pointer.  the source cancellation check runs again during apply.
func (t *Table) stageMove(rec *overlayRec, m *Mutation, from *InProgEntry, bypassAdmission bool) (Staged, error) {
	sim.BuggifyYield("queue.move.before_stage")
	t.qmu.Lock()
	defer t.qmu.Unlock()
	t.pruneCancelsLocked()
	drop := t.pendingCancelLocked(m, from) || t.tombstones.blocksMove(from, m.Pointer)
	patchMoveDecision(rec.payload, t.lastLSN.Load(), drop)
	return t.stageOrderedWithAdmission(rec, bypassAdmission)
}

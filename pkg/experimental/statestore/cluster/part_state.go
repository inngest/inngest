package cluster

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
)

type partReadToken struct {
	epoch    partition.OwnershipEpoch
	stateGen uint64
}

type (
	kvPartReadToken = partReadToken
	qPartReadToken  = partReadToken
)

// partLifecycleState owns the shared per-partition lifecycle, ownership epoch,
// fencing, and migration state machine embedded by KVGroup, QueueGroup, and
// future RunGroup partition structs.
type partLifecycleState struct {
	partID partition.PartitionID

	// mu guards partition lifecycle, fencing, epoch, and migration state.
	// Lock hierarchy: PartGroupMu -> PartGroupPartMu.
	// Never held across WAL I/O, Pebble I/O, or engine calls.
	mu lockrank.RWMutex[lockrank.PartGroupPartMu]

	localEpoch       partition.OwnershipEpoch
	epochControlLSN  uint64
	active           bool
	cpActivatedEpoch partition.OwnershipEpoch
	reclaimFencing      bool
	reclaimInProgress   bool
	reclaimFenceLatched bool
	reclaimed           bool

	freezeFencing      bool
	freezeInProgress   bool
	freezeFenceLatched bool
	frozen             bool
	frozenEpoch      partition.OwnershipEpoch
	frozenAtSeq      partition.PartitionSeq

	snapInstalled    bool
	snapEpoch        partition.OwnershipEpoch
	snapSeq          partition.PartitionSeq
	stagingTargetGen uint64
	snapDigest       uint64
	coldLogDigest    uint64
	committedSeq     partition.PartitionSeq

	inFlightWrites int
	writeDrainCh   chan struct{}

	// retired is set once the partition handle is detached/closed.
	retired atomic.Bool

	// stateGen increments on every freeze, unfreeze, activate, reclaim, or
	// epoch change so CheckReadStillValid detects races and ABA across reads.
	stateGen atomic.Uint64
}

func (p *partLifecycleState) beginWrite(reqEpoch partition.OwnershipEpoch) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reclaimed || p.reclaimFencing {
		return ErrPartReclaimed
	}
	if p.freezeFencing || p.frozen {
		return ErrPartFrozen
	}
	if !p.active || !p.localEpoch.Valid() {
		return ErrPartFutureEpoch
	}
	if err := mapPartEpochErr(partition.ValidateOwner(reqEpoch, p.localEpoch)); err != nil {
		return err
	}
	if p.cpActivatedEpoch < p.localEpoch {
		return ErrPartFutureEpoch
	}
	p.inFlightWrites++
	return nil
}

func (p *partLifecycleState) endWrite() {
	p.mu.Lock()
	p.inFlightWrites--
	if p.inFlightWrites <= 0 {
		p.inFlightWrites = 0
		if p.writeDrainCh != nil {
			close(p.writeDrainCh)
			p.writeDrainCh = nil
		}
	}
	p.mu.Unlock()
}

func (p *partLifecycleState) waitInFlightWrites(ctx context.Context) error {
	for {
		p.mu.Lock()
		if p.inFlightWrites <= 0 {
			p.mu.Unlock()
			return nil
		}
		if p.writeDrainCh == nil {
			p.writeDrainCh = make(chan struct{})
		}
		ch := p.writeDrainCh
		p.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return contextCauseOrErr(ctx)
		}
	}
}

func (p *partLifecycleState) checkAccessLocked(reqEpoch partition.OwnershipEpoch) (partReadToken, error) {
	if p.reclaimed || p.reclaimFencing {
		return partReadToken{}, ErrPartReclaimed
	}
	if p.freezeFencing || p.frozen {
		return partReadToken{}, ErrPartFrozen
	}
	if !p.active || !p.localEpoch.Valid() {
		return partReadToken{}, ErrPartFutureEpoch
	}
	if err := mapPartEpochErr(partition.ValidateOwner(reqEpoch, p.localEpoch)); err != nil {
		return partReadToken{}, err
	}
	if p.cpActivatedEpoch < p.localEpoch {
		return partReadToken{}, ErrPartFutureEpoch
	}
	return partReadToken{
		epoch:    p.localEpoch,
		stateGen: p.stateGen.Load(),
	}, nil
}

func (p *partLifecycleState) checkAccess(reqEpoch partition.OwnershipEpoch) (partReadToken, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.checkAccessLocked(reqEpoch)
}

// CheckReadStillValid verifies that this partition was not frozen, reclaimed,
// deactivated, or epoch-bumped while a linearizable read was executing.
func (p *partLifecycleState) CheckReadStillValid(tok partReadToken) error {
	if p == nil {
		return ErrPartNotFound
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.reclaimed || p.reclaimFencing {
		return ErrPartReclaimed
	}
	if p.freezeFencing || p.frozen {
		return ErrPartFrozen
	}
	if !p.active || !p.localEpoch.Valid() || p.cpActivatedEpoch < p.localEpoch {
		return ErrPartFutureEpoch
	}
	if p.localEpoch != tok.epoch || p.stateGen.Load() != tok.stateGen {
		return ErrPartStaleEpoch
	}
	return nil
}

func (p *partLifecycleState) ownershipEpoch() partition.OwnershipEpoch {
	p.mu.RLock()
	ep := p.localEpoch
	p.mu.RUnlock()
	return ep
}

func (p *partLifecycleState) beginFreeze(expectedEpoch partition.OwnershipEpoch) (alreadyFrozen bool, frozenAtSeq partition.PartitionSeq, drainCh chan struct{}, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reclaimed || p.reclaimFencing {
		return false, 0, nil, ErrPartReclaimed
	}
	if err := mapPartEpochErr(partition.ValidateOwner(expectedEpoch, p.localEpoch)); err != nil {
		return false, 0, nil, err
	}
	if p.frozen && p.frozenEpoch == expectedEpoch {
		return true, p.frozenAtSeq, nil, nil
	}
	p.freezeFencing = true
	p.freezeInProgress = true
	p.stateGen.Add(1)
	if p.inFlightWrites > 0 {
		if p.writeDrainCh == nil {
			p.writeDrainCh = make(chan struct{})
		}
		drainCh = p.writeDrainCh
	}
	return false, 0, drainCh, nil
}

func (p *partLifecycleState) recheckAfterFreezeDrain(expectedEpoch partition.OwnershipEpoch) (alreadyFrozen bool, frozenAtSeq partition.PartitionSeq, err error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.reclaimed || p.reclaimFencing {
		return false, 0, ErrPartReclaimed
	}
	if p.frozen && p.frozenEpoch == expectedEpoch {
		return true, p.frozenAtSeq, nil
	}
	if err := mapPartEpochErr(partition.ValidateOwner(expectedEpoch, p.localEpoch)); err != nil {
		return false, 0, err
	}
	return false, 0, nil
}

// rollbackFreeze finishes a FreezePartition attempt. Callers MUST pass
// keepFenced=true whenever partOpFreeze may already have been staged in the WAL
// (including on ErrMutationOutcomeUnknown) so freezeFencing is latched and
// cannot be cleared by a subsequent pre-WAL retry failure before explicit
// Truncate, Reset, Unfreeze, or Reclaim.
//
// If the partition already moved away from expectedEpoch (e.g. a concurrent
// epoch advance turned this FreezePartition into a no-op), any stale
// freezeFencing/freezeFenceLatched from expectedEpoch is cleared so the newer
// epoch is never bricked.
func (p *partLifecycleState) rollbackFreeze(keepFenced bool, expectedEpoch partition.OwnershipEpoch) (cleared bool) {
	p.mu.Lock()
	p.freezeInProgress = false
	if p.frozen || p.reclaimed {
		p.mu.Unlock()
		return false
	}
	if p.localEpoch != expectedEpoch {
		if p.freezeFencing || p.freezeFenceLatched {
			p.freezeFencing = false
			p.freezeFenceLatched = false
			p.stateGen.Add(1)
			cleared = true
		}
		p.mu.Unlock()
		return cleared
	}
	if keepFenced {
		if p.freezeFencing {
			p.freezeFenceLatched = true
		}
	} else if p.freezeFencing && !p.freezeFenceLatched {
		p.freezeFencing = false
		p.stateGen.Add(1)
		cleared = true
	}
	p.mu.Unlock()
	return cleared
}

func (p *partLifecycleState) beginReclaim() (alreadyReclaimed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reclaimed {
		return true
	}
	p.reclaimFencing = true
	p.reclaimInProgress = true
	p.stateGen.Add(1)
	return false
}

// rollbackReclaim finishes a ReclaimPartition attempt. Callers MUST pass
// keepFenced=true whenever partOpReclaim may already have been staged in the
// WAL (including on ErrMutationOutcomeUnknown) so reclaimFencing is latched and
// cannot be cleared by a subsequent pre-WAL retry failure before explicit
// Truncate, Reset, or committed Reclaim.
//
// If the partition already advanced to localEpoch >= reclaimBelow (e.g. a
// concurrent epoch advance turned this ReclaimPartition into a no-op), both
// reclaimFencing and reclaimFenceLatched are cleared so the newer epoch is
// never bricked.
func (p *partLifecycleState) rollbackReclaim(keepFenced bool, reclaimBelow partition.OwnershipEpoch) (cleared bool) {
	p.mu.Lock()
	p.reclaimInProgress = false
	if p.reclaimed {
		p.mu.Unlock()
		return false
	}
	if p.localEpoch >= reclaimBelow {
		if p.reclaimFencing || p.reclaimFenceLatched {
			p.reclaimFencing = false
			p.reclaimFenceLatched = false
			p.stateGen.Add(1)
			cleared = true
		}
		p.mu.Unlock()
		return cleared
	}
	if keepFenced {
		if p.reclaimFencing {
			p.reclaimFenceLatched = true
		}
	} else if p.reclaimFencing && !p.reclaimFenceLatched {
		p.reclaimFencing = false
		p.stateGen.Add(1)
		cleared = true
	}
	p.mu.Unlock()
	return cleared
}

// validateUnfreeze checks CAS ownership and enforces that the partition is
// currently frozen (frozen || freezeFencing) unless it is already unfrozen at
// newEpoch.
func (p *partLifecycleState) validateUnfreeze(expectedEpoch, newEpoch partition.OwnershipEpoch) (alreadyUnfrozen bool, err error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.reclaimed || p.reclaimFencing {
		return false, ErrPartReclaimed
	}
	if !p.frozen && !p.freezeFencing && p.active && p.localEpoch == newEpoch {
		return true, nil
	}
	if err := mapPartEpochErr(partition.ValidateOwner(expectedEpoch, p.localEpoch)); err != nil {
		return false, err
	}
	if !p.frozen && !p.freezeFencing {
		return false, fmt.Errorf("%w: partition %d is not frozen", ErrInvalidMessage, p.partID)
	}
	return false, nil
}

func (p *partLifecycleState) validateActivate(epoch partition.OwnershipEpoch, targetGen, curGen uint64) (alreadyActive bool, err error) {
	p.mu.RLock()
	reclaimed := p.reclaimed
	reclaimFencing := p.reclaimFencing
	localEpoch := p.localEpoch
	active := p.active
	frozen := p.frozen
	freezeFencing := p.freezeFencing
	p.mu.RUnlock()

	if reclaimed || reclaimFencing {
		return false, ErrPartReclaimed
	}
	if localEpoch > epoch {
		return false, ErrPartStaleEpoch
	}
	if targetGen > 0 && curGen > 0 && targetGen < curGen {
		return false, ErrPartStaleEpoch
	}
	if localEpoch == epoch && (frozen || freezeFencing) {
		return false, ErrPartFrozen
	}
	if active && !frozen && !freezeFencing && localEpoch == epoch {
		return true, nil
	}
	return false, nil
}

func (p *partLifecycleState) status(extraDurableSeq partition.PartitionSeq) PartStatusResp {
	p.mu.RLock()
	resp := PartStatusResp{
		LocalEpoch:    p.localEpoch,
		Active:        p.active,
		Frozen:        p.frozen,
		FrozenAtSeq:   p.frozenAtSeq,
		Reclaimed:     p.reclaimed,
		SnapInstalled: p.snapInstalled,
		DurableSeq:    p.committedSeq,
	}
	if p.snapInstalled {
		resp.SnapEpoch = p.snapEpoch
	}
	if p.active || p.snapInstalled {
		if extraDurableSeq > resp.DurableSeq {
			resp.DurableSeq = extraDurableSeq
		}
		if p.snapInstalled && p.snapSeq > resp.DurableSeq {
			resp.DurableSeq = p.snapSeq
		}
	}
	p.mu.RUnlock()
	return resp
}

// applyControlToMemory applies a quorum-committed control op to in-memory
// partition lifecycle state monotonically and epoch-fenced against reclaimed
// epochs and same-epoch downgrades.
func (p *partLifecycleState) applyControlToMemory(
	ctrl partControlOp,
	lsn uint64,
	reclaimedBelow partition.OwnershipEpoch,
	cpActivatedEpoch partition.OwnershipEpoch,
) (changed bool, didReclaim bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	switch ctrl.op {
	case partOpInit:
		if ctrl.epoch < reclaimedBelow {
			return false, false
		}
		if p.reclaimed || p.localEpoch > ctrl.epoch {
			return false, false
		}
		if p.localEpoch == ctrl.epoch && (p.frozen || p.freezeFencing || p.reclaimFencing) {
			return false, false
		}
		if p.localEpoch < ctrl.epoch {
			p.localEpoch = ctrl.epoch
			p.frozen = false
			p.freezeFencing = false
			p.freezeFenceLatched = false
			p.frozenEpoch = 0
			p.frozenAtSeq = 0
			p.reclaimFencing = false
			p.reclaimFenceLatched = false
		}
		if lsn > p.epochControlLSN {
			p.epochControlLSN = lsn
		}
		p.active = true
		if p.cpActivatedEpoch < ctrl.epoch {
			p.cpActivatedEpoch = ctrl.epoch
		}
		p.stateGen.Add(1)
		return true, false

	case partOpSnapInstall:
		if ctrl.snapEpoch < reclaimedBelow {
			return false, false
		}
		if ctrl.snapEpoch < p.localEpoch {
			return false, false
		}
		if ctrl.snapEpoch == p.localEpoch {
			if p.active || p.frozen || p.freezeFencing || p.reclaimed || p.reclaimFencing {
				return false, false
			}
			if ctrl.snapSeq < p.committedSeq {
				return false, false
			}
			if ctrl.targetGen > 0 && p.stagingTargetGen > ctrl.targetGen {
				return false, false
			}
		} else {
			p.localEpoch = ctrl.snapEpoch
			if lsn > p.epochControlLSN {
				p.epochControlLSN = lsn
			}
			p.active = false
			p.reclaimed = false
			p.reclaimFencing = false
			p.reclaimFenceLatched = false
			p.frozen = false
			p.freezeFencing = false
			p.freezeFenceLatched = false
			p.frozenEpoch = 0
			p.frozenAtSeq = 0
		}
		p.snapInstalled = true
		p.snapEpoch = ctrl.snapEpoch
		p.snapSeq = ctrl.snapSeq
		if ctrl.targetGen > p.stagingTargetGen {
			p.stagingTargetGen = ctrl.targetGen
		}
		if ctrl.snapDigest != 0 {
			p.snapDigest = ctrl.snapDigest
		}
		if ctrl.coldLogDigest != 0 {
			p.coldLogDigest = ctrl.coldLogDigest
		}
		if ctrl.snapSeq > p.committedSeq {
			p.committedSeq = ctrl.snapSeq
		}
		p.stateGen.Add(1)
		return true, false

	case partOpFreeze:
		if ctrl.frozenEpoch < reclaimedBelow {
			return false, false
		}
		if p.localEpoch != ctrl.frozenEpoch || p.reclaimed {
			return false, false
		}
		p.frozen = true
		p.freezeFencing = true
		p.freezeFenceLatched = false
		p.frozenEpoch = ctrl.frozenEpoch
		p.frozenAtSeq = ctrl.frozenAtSeq
		if ctrl.frozenAtSeq > p.committedSeq {
			p.committedSeq = ctrl.frozenAtSeq
		}
		p.stateGen.Add(1)
		return true, false

	case partOpUnfreeze:
		if ctrl.expectedEpoch < reclaimedBelow || ctrl.newEpoch <= reclaimedBelow {
			return false, false
		}
		// Unfreeze strictly advances epoch (newEpoch > expectedEpoch).
		// Reject same-epoch replays (localEpoch >= newEpoch) so a replayed
		// unfreeze can never clear a subsequent freeze at newEpoch.
		if p.localEpoch >= ctrl.newEpoch || p.reclaimed {
			return false, false
		}
		p.frozen = false
		p.freezeFencing = false
		p.freezeFenceLatched = false
		p.frozenEpoch = 0
		p.frozenAtSeq = 0
		p.localEpoch = ctrl.newEpoch
		if lsn > p.epochControlLSN {
			p.epochControlLSN = lsn
		}
		p.active = true
		if (cpActivatedEpoch >= ctrl.expectedEpoch || p.cpActivatedEpoch >= ctrl.expectedEpoch) && p.cpActivatedEpoch < ctrl.newEpoch {
			p.cpActivatedEpoch = ctrl.newEpoch
		}
		p.stateGen.Add(1)
		return true, false

	case partOpActivate:
		if ctrl.epoch < reclaimedBelow {
			return false, false
		}
		if p.localEpoch > ctrl.epoch {
			return false, false
		}
		if p.localEpoch == ctrl.epoch && (p.frozen || p.freezeFencing || p.reclaimed || p.reclaimFencing) {
			return false, false
		}
		p.localEpoch = ctrl.epoch
		if lsn > p.epochControlLSN {
			p.epochControlLSN = lsn
		}
		p.active = true
		p.frozen = false
		p.freezeFencing = false
		p.freezeFenceLatched = false
		p.frozenEpoch = 0
		p.frozenAtSeq = 0
		p.reclaimed = false
		p.reclaimFencing = false
		p.reclaimFenceLatched = false
		if cpActivatedEpoch > p.cpActivatedEpoch {
			p.cpActivatedEpoch = cpActivatedEpoch
		}
		if ctrl.expectedSeq > p.committedSeq {
			p.committedSeq = ctrl.expectedSeq
		}
		p.stateGen.Add(1)
		return true, false

	case partOpReclaim:
		if p.localEpoch < ctrl.reclaimBelowEpoch {
			p.reclaimed = true
			p.reclaimFencing = true
			p.reclaimFenceLatched = false
			p.active = false
			p.frozen = false
			p.frozenEpoch = 0
			p.frozenAtSeq = 0
			p.snapInstalled = false
			p.snapSeq = 0
			p.snapEpoch = 0
			p.cpActivatedEpoch = 0
			p.freezeFencing = true
			p.freezeFenceLatched = false
			p.stateGen.Add(1)
			return true, true
		}
		return false, false
	}
	return false, false
}

// clearStuckFreezeFencing clears freezeFenceLatched (even while an in-flight
// FreezePartition is unwinding) and clears freezeFencing once no FreezePartition
// call or surviving queued partOpFreeze remains active.
func (p *partLifecycleState) clearStuckFreezeFencing(hasPendingFreeze bool) bool {
	p.mu.Lock()
	cleared := false
	if !p.frozen && !p.reclaimed && !hasPendingFreeze {
		p.freezeFenceLatched = false
		if p.freezeFencing && !p.freezeInProgress {
			p.freezeFencing = false
			p.stateGen.Add(1)
			cleared = true
		}
	}
	p.mu.Unlock()
	return cleared
}

// clearStuckReclaimFencing clears reclaimFenceLatched (even while an in-flight
// ReclaimPartition is unwinding) and clears reclaimFencing once no
// ReclaimPartition call or surviving queued partOpReclaim remains active.
func (p *partLifecycleState) clearStuckReclaimFencing(hasPendingReclaim bool) bool {
	p.mu.Lock()
	cleared := false
	if !p.reclaimed && !hasPendingReclaim {
		p.reclaimFenceLatched = false
		if p.reclaimFencing && !p.reclaimInProgress {
			p.reclaimFencing = false
			p.stateGen.Add(1)
			cleared = true
		}
	}
	p.mu.Unlock()
	return cleared
}

// isPartControlStale is the single authoritative predicate determining whether
// a replicated WAL control op is already superseded by durable reclaim
// tombstones (rb / meta.ReclaimedBelowEpoch) or durable partition metadata in
// pebblepool.
func isPartControlStale(ctrl partControlOp, rb partition.OwnershipEpoch, meta pebblepool.PartitionMeta) bool {
	if meta.ReclaimedBelowEpoch > 0 && partition.OwnershipEpoch(meta.ReclaimedBelowEpoch) > rb {
		rb = partition.OwnershipEpoch(meta.ReclaimedBelowEpoch)
	}
	var (
		engEpoch     partition.OwnershipEpoch
		engState     pebblepool.PartitionState
		engSeq       partition.PartitionSeq
		engTargetGen uint64
	)
	if meta.State != pebblepool.StateDeleted && meta.State.Valid() {
		engEpoch = partition.OwnershipEpoch(meta.OwnershipEpoch)
		engState = meta.State
		engSeq = partition.PartitionSeq(meta.AppliedPartitionSeq)
		engTargetGen = meta.StagingTargetGen
	}
	switch ctrl.op {
	case partOpInit:
		return ctrl.epoch < rb || engEpoch > ctrl.epoch ||
			(engEpoch == ctrl.epoch && (engState == pebblepool.StateActive || engState == pebblepool.StateFrozen))
	case partOpSnapInstall:
		return ctrl.snapEpoch < rb || engEpoch > ctrl.snapEpoch ||
			(engEpoch == ctrl.snapEpoch && (engState == pebblepool.StateActive || engState == pebblepool.StateFrozen ||
				engSeq > ctrl.snapSeq || (ctrl.targetGen > 0 && engTargetGen > ctrl.targetGen)))
	case partOpFreeze:
		return ctrl.frozenEpoch < rb || engEpoch > ctrl.frozenEpoch
	case partOpUnfreeze:
		return ctrl.expectedEpoch < rb || ctrl.newEpoch <= rb || engEpoch >= ctrl.newEpoch
	case partOpActivate:
		return ctrl.epoch < rb || engEpoch > ctrl.epoch ||
			(engEpoch == ctrl.epoch && (engState == pebblepool.StateActive || engState == pebblepool.StateFrozen))
	case partOpReclaim:
		return ctrl.reclaimBelowEpoch <= rb || (engEpoch > 0 && engEpoch >= ctrl.reclaimBelowEpoch)
	default:
		return false
	}
}

// validatePartSnapInstallLocalData enforces follower fail-closed checks for
// partOpSnapInstall across KVGroup, QueueGroup, and future RunGroup:
//   - snapSeq > 0: local partition must exist with matching epoch, seq, snapDigest,
//     and optional coldLogDigest; otherwise fails closed with shard.ErrNeedsCatchup.
//   - snapSeq == 0: fails closed if local partition holds stale non-empty keys,
//     earlier-epoch data, stale coldlog segments, or a mismatched digest.
func validatePartSnapInstallLocalData(
	partID partition.PartitionID,
	ctrl partControlOp,
	hasPart bool,
	meta pebblepool.PartitionMeta,
	coldLogDigestFn func() uint64,
) error {
	if ctrl.snapSeq > 0 {
		if !hasPart {
			return fmt.Errorf("%w: follower missing imported snapshot for partition %d seq %d",
				shard.ErrNeedsCatchup, partID, ctrl.snapSeq)
		}
		if meta.State == pebblepool.StateDeleted ||
			meta.OwnershipEpoch < uint64(ctrl.snapEpoch) ||
			meta.AppliedPartitionSeq < uint64(ctrl.snapSeq) {
			return fmt.Errorf("%w: follower snapshot incomplete for partition %d (have epoch=%d seq=%d, need epoch=%d seq=%d)",
				shard.ErrNeedsCatchup, partID, meta.OwnershipEpoch, meta.AppliedPartitionSeq, ctrl.snapEpoch, ctrl.snapSeq)
		}
		if ctrl.snapDigest != 0 && meta.SnapDigest != ctrl.snapDigest {
			return fmt.Errorf("%w: follower snapshot digest mismatch for partition %d (have 0x%x, need 0x%x)",
				shard.ErrNeedsCatchup, partID, meta.SnapDigest, ctrl.snapDigest)
		}
		if ctrl.coldLogDigest != 0 && coldLogDigestFn != nil {
			if gotCLDigest := coldLogDigestFn(); gotCLDigest != ctrl.coldLogDigest {
				return fmt.Errorf("%w: follower coldlog digest mismatch for partition %d (have 0x%x, need 0x%x)",
					shard.ErrNeedsCatchup, partID, gotCLDigest, ctrl.coldLogDigest)
			}
		}
		return nil
	}
	if hasPart {
		if meta.State != pebblepool.StateDeleted &&
			(meta.AppliedPartitionSeq > 0 ||
				(meta.OwnershipEpoch > 0 && meta.OwnershipEpoch < uint64(ctrl.snapEpoch)) ||
				(ctrl.snapDigest != 0 && meta.SnapDigest != 0 && meta.SnapDigest != ctrl.snapDigest)) {
			return fmt.Errorf("%w: follower holds stale local data for empty snap install on partition %d (have epoch=%d seq=%d digest=0x%x, snap epoch=%d digest=0x%x)",
				shard.ErrNeedsCatchup, partID, meta.OwnershipEpoch, meta.AppliedPartitionSeq, meta.SnapDigest, ctrl.snapEpoch, ctrl.snapDigest)
		}
		if ctrl.coldLogDigest != 0 && coldLogDigestFn != nil {
			if gotCLDigest := coldLogDigestFn(); gotCLDigest != ctrl.coldLogDigest {
				return fmt.Errorf("%w: follower holds stale coldlog segments for empty snap install on partition %d (have 0x%x, need 0x%x)",
					shard.ErrNeedsCatchup, partID, gotCLDigest, ctrl.coldLogDigest)
			}
		}
	}
	return nil
}

func mapPartEpochErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, partition.ErrStaleOwnershipEpoch) {
		return ErrPartStaleEpoch
	}
	if errors.Is(err, partition.ErrFutureOwnershipEpoch) {
		return ErrPartFutureEpoch
	}
	return err
}

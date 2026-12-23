package partgroup

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/wire"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
)

// ReadToken snapshots partition ownership epoch and stateGen at read admission
// so CheckReadStillValid detects concurrent freeze, reclaim, deactivation, or
// epoch ABA races while a linearizable read executes.
type ReadToken struct {
	Epoch    partition.OwnershipEpoch
	StateGen uint64
}

// LifecycleState owns the shared per-partition lifecycle, ownership epoch,
// fencing, and migration state machine embedded by KVGroup, QueueGroup, and
// future RunGroup partition structs.
type LifecycleState struct {
	PartID partition.PartitionID

	// Mu guards partition lifecycle, fencing, epoch, and migration state.
	// Lock hierarchy: PartGroupMu -> PartGroupPartMu.
	// Never held across WAL I/O, Pebble I/O, or engine calls.
	Mu lockrank.RWMutex[lockrank.PartGroupPartMu]

	LocalEpoch          partition.OwnershipEpoch
	EpochControlLSN     uint64
	Active              bool
	CPActivatedEpoch    partition.OwnershipEpoch
	ReclaimFencing      bool
	ReclaimInProgress   bool
	ReclaimFenceLatched bool
	Reclaimed           bool

	FreezeFencing      bool
	FreezeInProgress   bool
	FreezeFenceLatched bool
	Frozen             bool
	FrozenEpoch        partition.OwnershipEpoch
	FrozenAtSeq        partition.PartitionSeq

	SnapInstalled    bool
	SnapEpoch        partition.OwnershipEpoch
	SnapSeq          partition.PartitionSeq
	StagingTargetGen uint64
	SnapDigest       uint64
	ColdLogDigest    uint64
	CommittedSeq     partition.PartitionSeq

	InFlightWrites int
	writeDrainCh   chan struct{}

	// Retired is set once the partition handle is detached/closed.
	Retired atomic.Bool

	// StateGen increments on every freeze, unfreeze, activate, reclaim, or
	// epoch change so CheckReadStillValid detects races and ABA across reads.
	StateGen atomic.Uint64
}

func (p *LifecycleState) BeginWrite(reqEpoch partition.OwnershipEpoch) error {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	if p.Reclaimed || p.ReclaimFencing {
		return wire.ErrPartReclaimed
	}
	if p.FreezeFencing || p.Frozen {
		return wire.ErrPartFrozen
	}
	if !p.Active || !p.LocalEpoch.Valid() {
		return wire.ErrPartFutureEpoch
	}
	if err := MapEpochErr(partition.ValidateOwner(reqEpoch, p.LocalEpoch)); err != nil {
		return err
	}
	if p.CPActivatedEpoch < p.LocalEpoch {
		return wire.ErrPartFutureEpoch
	}
	p.InFlightWrites++
	return nil
}

func (p *LifecycleState) EndWrite() {
	p.Mu.Lock()
	p.InFlightWrites--
	if p.InFlightWrites <= 0 {
		p.InFlightWrites = 0
		if p.writeDrainCh != nil {
			close(p.writeDrainCh)
			p.writeDrainCh = nil
		}
	}
	p.Mu.Unlock()
}

func (p *LifecycleState) WaitInFlightWrites(ctx context.Context) error {
	for {
		p.Mu.Lock()
		if p.InFlightWrites <= 0 {
			p.Mu.Unlock()
			return nil
		}
		if p.writeDrainCh == nil {
			p.writeDrainCh = make(chan struct{})
		}
		ch := p.writeDrainCh
		p.Mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return contextCauseOrErr(ctx)
		}
	}
}

func (p *LifecycleState) CheckAccessLocked(reqEpoch partition.OwnershipEpoch) (ReadToken, error) {
	if p.Reclaimed || p.ReclaimFencing {
		return ReadToken{}, wire.ErrPartReclaimed
	}
	if p.FreezeFencing || p.Frozen {
		return ReadToken{}, wire.ErrPartFrozen
	}
	if !p.Active || !p.LocalEpoch.Valid() {
		return ReadToken{}, wire.ErrPartFutureEpoch
	}
	if err := MapEpochErr(partition.ValidateOwner(reqEpoch, p.LocalEpoch)); err != nil {
		return ReadToken{}, err
	}
	if p.CPActivatedEpoch < p.LocalEpoch {
		return ReadToken{}, wire.ErrPartFutureEpoch
	}
	return ReadToken{
		Epoch:    p.LocalEpoch,
		StateGen: p.StateGen.Load(),
	}, nil
}

func (p *LifecycleState) CheckAccess(reqEpoch partition.OwnershipEpoch) (ReadToken, error) {
	p.Mu.RLock()
	defer p.Mu.RUnlock()
	return p.CheckAccessLocked(reqEpoch)
}

// CheckReadStillValid verifies that this partition was not frozen, reclaimed,
// deactivated, or epoch-bumped while a linearizable read was executing.
func (p *LifecycleState) CheckReadStillValid(tok ReadToken) error {
	if p == nil {
		return wire.ErrPartNotFound
	}
	p.Mu.RLock()
	defer p.Mu.RUnlock()
	if p.Reclaimed || p.ReclaimFencing {
		return wire.ErrPartReclaimed
	}
	if p.FreezeFencing || p.Frozen {
		return wire.ErrPartFrozen
	}
	if !p.Active || !p.LocalEpoch.Valid() || p.CPActivatedEpoch < p.LocalEpoch {
		return wire.ErrPartFutureEpoch
	}
	if p.LocalEpoch != tok.Epoch || p.StateGen.Load() != tok.StateGen {
		return wire.ErrPartStaleEpoch
	}
	return nil
}

func (p *LifecycleState) OwnershipEpoch() partition.OwnershipEpoch {
	p.Mu.RLock()
	ep := p.LocalEpoch
	p.Mu.RUnlock()
	return ep
}

func (p *LifecycleState) BeginFreeze(expectedEpoch partition.OwnershipEpoch) (alreadyFrozen bool, frozenAtSeq partition.PartitionSeq, drainCh chan struct{}, err error) {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	if p.Reclaimed || p.ReclaimFencing {
		return false, 0, nil, wire.ErrPartReclaimed
	}
	if err := MapEpochErr(partition.ValidateOwner(expectedEpoch, p.LocalEpoch)); err != nil {
		return false, 0, nil, err
	}
	if p.Frozen && p.FrozenEpoch == expectedEpoch {
		return true, p.FrozenAtSeq, nil, nil
	}
	p.FreezeFencing = true
	p.FreezeInProgress = true
	p.StateGen.Add(1)
	if p.InFlightWrites > 0 {
		if p.writeDrainCh == nil {
			p.writeDrainCh = make(chan struct{})
		}
		drainCh = p.writeDrainCh
	}
	return false, 0, drainCh, nil
}

func (p *LifecycleState) RecheckAfterFreezeDrain(expectedEpoch partition.OwnershipEpoch) (alreadyFrozen bool, frozenAtSeq partition.PartitionSeq, err error) {
	p.Mu.RLock()
	defer p.Mu.RUnlock()
	if p.Reclaimed || p.ReclaimFencing {
		return false, 0, wire.ErrPartReclaimed
	}
	if p.Frozen && p.FrozenEpoch == expectedEpoch {
		return true, p.FrozenAtSeq, nil
	}
	if err := MapEpochErr(partition.ValidateOwner(expectedEpoch, p.LocalEpoch)); err != nil {
		return false, 0, err
	}
	return false, 0, nil
}

// RollbackFreeze finishes a FreezePartition attempt. Callers MUST pass
// keepFenced=true whenever OpFreeze may already have been staged in the WAL
// (including on ErrMutationOutcomeUnknown) so FreezeFencing is latched and
// cannot be cleared by a subsequent pre-WAL retry failure before explicit
// Truncate, Reset, Unfreeze, or Reclaim.
//
// If the partition already moved away from expectedEpoch (e.g. a concurrent
// epoch advance turned this FreezePartition into a no-op), any stale
// FreezeFencing/FreezeFenceLatched from expectedEpoch is cleared so the newer
// epoch is never bricked.
func (p *LifecycleState) RollbackFreeze(keepFenced bool, expectedEpoch partition.OwnershipEpoch) (cleared bool) {
	p.Mu.Lock()
	p.FreezeInProgress = false
	if p.Frozen || p.Reclaimed {
		p.Mu.Unlock()
		return false
	}
	if p.LocalEpoch != expectedEpoch {
		if p.FreezeFencing || p.FreezeFenceLatched {
			p.FreezeFencing = false
			p.FreezeFenceLatched = false
			p.StateGen.Add(1)
			cleared = true
		}
		p.Mu.Unlock()
		return cleared
	}
	if keepFenced {
		if p.FreezeFencing {
			p.FreezeFenceLatched = true
		}
	} else if p.FreezeFencing && !p.FreezeFenceLatched {
		p.FreezeFencing = false
		p.StateGen.Add(1)
		cleared = true
	}
	p.Mu.Unlock()
	return cleared
}

func (p *LifecycleState) BeginReclaim() (alreadyReclaimed bool) {
	p.Mu.Lock()
	defer p.Mu.Unlock()
	if p.Reclaimed {
		return true
	}
	p.ReclaimFencing = true
	p.ReclaimInProgress = true
	p.StateGen.Add(1)
	return false
}

// RollbackReclaim finishes a ReclaimPartition attempt. Callers MUST pass
// keepFenced=true whenever OpReclaim may already have been staged in the WAL
// (including on ErrMutationOutcomeUnknown) so ReclaimFencing is latched and
// cannot be cleared by a subsequent pre-WAL retry failure before explicit
// Truncate, Reset, or committed Reclaim.
//
// If the partition already advanced to LocalEpoch >= reclaimBelow (e.g. a
// concurrent epoch advance turned this ReclaimPartition into a no-op), both
// ReclaimFencing and ReclaimFenceLatched are cleared so the newer epoch is
// never bricked.
func (p *LifecycleState) RollbackReclaim(keepFenced bool, reclaimBelow partition.OwnershipEpoch) (cleared bool) {
	p.Mu.Lock()
	p.ReclaimInProgress = false
	if p.Reclaimed {
		p.Mu.Unlock()
		return false
	}
	if p.LocalEpoch >= reclaimBelow {
		if p.ReclaimFencing || p.ReclaimFenceLatched {
			p.ReclaimFencing = false
			p.ReclaimFenceLatched = false
			p.StateGen.Add(1)
			cleared = true
		}
		p.Mu.Unlock()
		return cleared
	}
	if keepFenced {
		if p.ReclaimFencing {
			p.ReclaimFenceLatched = true
		}
	} else if p.ReclaimFencing && !p.ReclaimFenceLatched {
		p.ReclaimFencing = false
		p.StateGen.Add(1)
		cleared = true
	}
	p.Mu.Unlock()
	return cleared
}

// ValidateUnfreeze checks CAS ownership and enforces that the partition is
// currently frozen (Frozen || FreezeFencing) unless it is already unfrozen at
// newEpoch.
func (p *LifecycleState) ValidateUnfreeze(expectedEpoch, newEpoch partition.OwnershipEpoch) (alreadyUnfrozen bool, err error) {
	p.Mu.RLock()
	defer p.Mu.RUnlock()
	if p.Reclaimed || p.ReclaimFencing {
		return false, wire.ErrPartReclaimed
	}
	if !p.Frozen && !p.FreezeFencing && p.Active && p.LocalEpoch == newEpoch {
		return true, nil
	}
	if err := MapEpochErr(partition.ValidateOwner(expectedEpoch, p.LocalEpoch)); err != nil {
		return false, err
	}
	if !p.Frozen && !p.FreezeFencing {
		return false, fmt.Errorf("%w: partition %d is not frozen", wire.ErrInvalidMessage, p.PartID)
	}
	return false, nil
}

func (p *LifecycleState) ValidateActivate(epoch partition.OwnershipEpoch, targetGen, curGen uint64) (alreadyActive bool, err error) {
	p.Mu.RLock()
	reclaimed := p.Reclaimed
	reclaimFencing := p.ReclaimFencing
	localEpoch := p.LocalEpoch
	active := p.Active
	frozen := p.Frozen
	freezeFencing := p.FreezeFencing
	p.Mu.RUnlock()

	if reclaimed || reclaimFencing {
		return false, wire.ErrPartReclaimed
	}
	if localEpoch > epoch {
		return false, wire.ErrPartStaleEpoch
	}
	if targetGen > 0 && curGen > 0 && targetGen < curGen {
		return false, wire.ErrPartStaleEpoch
	}
	if localEpoch == epoch && (frozen || freezeFencing) {
		return false, wire.ErrPartFrozen
	}
	if active && !frozen && !freezeFencing && localEpoch == epoch {
		return true, nil
	}
	return false, nil
}

func (p *LifecycleState) Status(extraDurableSeq partition.PartitionSeq) wire.PartStatusResp {
	p.Mu.RLock()
	resp := wire.PartStatusResp{
		LocalEpoch:    p.LocalEpoch,
		Active:        p.Active,
		Frozen:        p.Frozen,
		FrozenAtSeq:   p.FrozenAtSeq,
		Reclaimed:     p.Reclaimed,
		SnapInstalled: p.SnapInstalled,
		DurableSeq:    p.CommittedSeq,
	}
	if p.SnapInstalled {
		resp.SnapEpoch = p.SnapEpoch
	}
	if p.Active || p.SnapInstalled {
		if extraDurableSeq > resp.DurableSeq {
			resp.DurableSeq = extraDurableSeq
		}
		if p.SnapInstalled && p.SnapSeq > resp.DurableSeq {
			resp.DurableSeq = p.SnapSeq
		}
	}
	p.Mu.RUnlock()
	return resp
}

// ApplyControlToMemory applies a quorum-committed control op to in-memory
// partition lifecycle state monotonically and epoch-fenced against reclaimed
// epochs and same-epoch downgrades.
func (p *LifecycleState) ApplyControlToMemory(
	ctrl ControlOp,
	lsn uint64,
	reclaimedBelow partition.OwnershipEpoch,
	cpActivatedEpoch partition.OwnershipEpoch,
) (changed bool, didReclaim bool) {
	p.Mu.Lock()
	defer p.Mu.Unlock()

	switch ctrl.Op {
	case OpInit:
		if ctrl.Epoch < reclaimedBelow {
			return false, false
		}
		if p.Reclaimed || p.LocalEpoch > ctrl.Epoch {
			return false, false
		}
		if p.LocalEpoch == ctrl.Epoch && (p.Frozen || p.FreezeFencing || p.ReclaimFencing) {
			return false, false
		}
		if p.LocalEpoch < ctrl.Epoch {
			p.LocalEpoch = ctrl.Epoch
			p.Frozen = false
			p.FreezeFencing = false
			p.FreezeFenceLatched = false
			p.FrozenEpoch = 0
			p.FrozenAtSeq = 0
			p.ReclaimFencing = false
			p.ReclaimFenceLatched = false
		}
		if lsn > p.EpochControlLSN {
			p.EpochControlLSN = lsn
		}
		p.Active = true
		if p.CPActivatedEpoch < ctrl.Epoch {
			p.CPActivatedEpoch = ctrl.Epoch
		}
		p.StateGen.Add(1)
		return true, false

	case OpSnapInstall:
		if ctrl.SnapEpoch < reclaimedBelow {
			return false, false
		}
		if ctrl.SnapEpoch < p.LocalEpoch {
			return false, false
		}
		if ctrl.SnapEpoch == p.LocalEpoch {
			if p.Active || p.Frozen || p.FreezeFencing || p.Reclaimed || p.ReclaimFencing {
				return false, false
			}
			if ctrl.SnapSeq < p.CommittedSeq {
				return false, false
			}
			if ctrl.TargetGen > 0 && p.StagingTargetGen > ctrl.TargetGen {
				return false, false
			}
		} else {
			p.LocalEpoch = ctrl.SnapEpoch
			if lsn > p.EpochControlLSN {
				p.EpochControlLSN = lsn
			}
			p.Active = false
			p.Reclaimed = false
			p.ReclaimFencing = false
			p.ReclaimFenceLatched = false
			p.Frozen = false
			p.FreezeFencing = false
			p.FreezeFenceLatched = false
			p.FrozenEpoch = 0
			p.FrozenAtSeq = 0
		}
		p.SnapInstalled = true
		p.SnapEpoch = ctrl.SnapEpoch
		p.SnapSeq = ctrl.SnapSeq
		if ctrl.TargetGen > p.StagingTargetGen {
			p.StagingTargetGen = ctrl.TargetGen
		}
		if ctrl.SnapDigest != 0 {
			p.SnapDigest = ctrl.SnapDigest
		}
		if ctrl.ColdLogDigest != 0 {
			p.ColdLogDigest = ctrl.ColdLogDigest
		}
		if ctrl.SnapSeq > p.CommittedSeq {
			p.CommittedSeq = ctrl.SnapSeq
		}
		p.StateGen.Add(1)
		return true, false

	case OpFreeze:
		if ctrl.FrozenEpoch < reclaimedBelow {
			return false, false
		}
		if p.LocalEpoch != ctrl.FrozenEpoch || p.Reclaimed {
			return false, false
		}
		p.Frozen = true
		p.FreezeFencing = true
		p.FreezeFenceLatched = false
		p.FrozenEpoch = ctrl.FrozenEpoch
		p.FrozenAtSeq = ctrl.FrozenAtSeq
		if ctrl.FrozenAtSeq > p.CommittedSeq {
			p.CommittedSeq = ctrl.FrozenAtSeq
		}
		p.StateGen.Add(1)
		return true, false

	case OpUnfreeze:
		if ctrl.ExpectedEpoch < reclaimedBelow || ctrl.NewEpoch <= reclaimedBelow {
			return false, false
		}
		// Unfreeze strictly advances epoch (NewEpoch > ExpectedEpoch).
		// Reject same-epoch replays (LocalEpoch >= NewEpoch) so a replayed
		// unfreeze can never clear a subsequent freeze at NewEpoch.
		if p.LocalEpoch >= ctrl.NewEpoch || p.Reclaimed {
			return false, false
		}
		p.Frozen = false
		p.FreezeFencing = false
		p.FreezeFenceLatched = false
		p.FrozenEpoch = 0
		p.FrozenAtSeq = 0
		p.LocalEpoch = ctrl.NewEpoch
		if lsn > p.EpochControlLSN {
			p.EpochControlLSN = lsn
		}
		p.Active = true
		if (cpActivatedEpoch >= ctrl.ExpectedEpoch || p.CPActivatedEpoch >= ctrl.ExpectedEpoch) && p.CPActivatedEpoch < ctrl.NewEpoch {
			p.CPActivatedEpoch = ctrl.NewEpoch
		}
		p.StateGen.Add(1)
		return true, false

	case OpActivate:
		if ctrl.Epoch < reclaimedBelow {
			return false, false
		}
		if p.LocalEpoch > ctrl.Epoch {
			return false, false
		}
		if p.LocalEpoch == ctrl.Epoch && (p.Frozen || p.FreezeFencing || p.Reclaimed || p.ReclaimFencing) {
			return false, false
		}
		p.LocalEpoch = ctrl.Epoch
		if lsn > p.EpochControlLSN {
			p.EpochControlLSN = lsn
		}
		p.Active = true
		p.Frozen = false
		p.FreezeFencing = false
		p.FreezeFenceLatched = false
		p.FrozenEpoch = 0
		p.FrozenAtSeq = 0
		p.Reclaimed = false
		p.ReclaimFencing = false
		p.ReclaimFenceLatched = false
		if cpActivatedEpoch > p.CPActivatedEpoch {
			p.CPActivatedEpoch = cpActivatedEpoch
		}
		if ctrl.ExpectedSeq > p.CommittedSeq {
			p.CommittedSeq = ctrl.ExpectedSeq
		}
		p.StateGen.Add(1)
		return true, false

	case OpReclaim:
		if p.LocalEpoch < ctrl.ReclaimBelowEpoch {
			p.Reclaimed = true
			p.ReclaimFencing = true
			p.ReclaimFenceLatched = false
			p.Active = false
			p.Frozen = false
			p.FrozenEpoch = 0
			p.FrozenAtSeq = 0
			p.SnapInstalled = false
			p.SnapSeq = 0
			p.SnapEpoch = 0
			p.CPActivatedEpoch = 0
			p.FreezeFencing = true
			p.FreezeFenceLatched = false
			p.StateGen.Add(1)
			return true, true
		}
		return false, false
	}
	return false, false
}

// ClearStuckFreezeFencing clears FreezeFenceLatched (even while an in-flight
// FreezePartition is unwinding) and clears FreezeFencing once no FreezePartition
// call or surviving queued OpFreeze remains active.
func (p *LifecycleState) ClearStuckFreezeFencing(hasPendingFreeze bool) bool {
	p.Mu.Lock()
	cleared := false
	if !p.Frozen && !p.Reclaimed && !hasPendingFreeze {
		p.FreezeFenceLatched = false
		if p.FreezeFencing && !p.FreezeInProgress {
			p.FreezeFencing = false
			p.StateGen.Add(1)
			cleared = true
		}
	}
	p.Mu.Unlock()
	return cleared
}

// ClearStuckReclaimFencing clears ReclaimFenceLatched (even while an in-flight
// ReclaimPartition is unwinding) and clears ReclaimFencing once no
// ReclaimPartition call or surviving queued OpReclaim remains active.
func (p *LifecycleState) ClearStuckReclaimFencing(hasPendingReclaim bool) bool {
	p.Mu.Lock()
	cleared := false
	if !p.Reclaimed && !hasPendingReclaim {
		p.ReclaimFenceLatched = false
		if p.ReclaimFencing && !p.ReclaimInProgress {
			p.ReclaimFencing = false
			p.StateGen.Add(1)
			cleared = true
		}
	}
	p.Mu.Unlock()
	return cleared
}

// IsControlStale is the single authoritative predicate determining whether a
// replicated WAL control op is already superseded by durable reclaim
// tombstones (rb / meta.ReclaimedBelowEpoch) or durable partition metadata in
// pebblepool.
func IsControlStale(ctrl ControlOp, rb partition.OwnershipEpoch, meta pebblepool.PartitionMeta) bool {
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
	switch ctrl.Op {
	case OpInit:
		return ctrl.Epoch < rb || engEpoch > ctrl.Epoch ||
			(engEpoch == ctrl.Epoch && (engState == pebblepool.StateActive || engState == pebblepool.StateFrozen))
	case OpSnapInstall:
		return ctrl.SnapEpoch < rb || engEpoch > ctrl.SnapEpoch ||
			(engEpoch == ctrl.SnapEpoch && (engState == pebblepool.StateActive || engState == pebblepool.StateFrozen ||
				engSeq > ctrl.SnapSeq || (ctrl.TargetGen > 0 && engTargetGen > ctrl.TargetGen)))
	case OpFreeze:
		return ctrl.FrozenEpoch < rb || engEpoch > ctrl.FrozenEpoch
	case OpUnfreeze:
		return ctrl.ExpectedEpoch < rb || ctrl.NewEpoch <= rb || engEpoch >= ctrl.NewEpoch
	case OpActivate:
		return ctrl.Epoch < rb || engEpoch > ctrl.Epoch ||
			(engEpoch == ctrl.Epoch && (engState == pebblepool.StateActive || engState == pebblepool.StateFrozen))
	case OpReclaim:
		return ctrl.ReclaimBelowEpoch <= rb || (engEpoch > 0 && engEpoch >= ctrl.ReclaimBelowEpoch)
	default:
		return false
	}
}

// ValidateSnapInstallLocalData enforces follower fail-closed checks for
// OpSnapInstall across KVGroup, QueueGroup, and future RunGroup:
//   - SnapSeq > 0: local partition must exist with matching epoch, seq,
//     SnapDigest, and optional ColdLogDigest; otherwise fails closed with
//     shard.ErrNeedsCatchup.
//   - SnapSeq == 0: fails closed if local partition holds stale non-empty keys,
//     earlier-epoch data, stale coldlog segments, or a mismatched digest.
func ValidateSnapInstallLocalData(
	partID partition.PartitionID,
	ctrl ControlOp,
	hasPart bool,
	meta pebblepool.PartitionMeta,
	coldLogDigestFn func() uint64,
) error {
	if ctrl.SnapSeq > 0 {
		if !hasPart {
			return fmt.Errorf("%w: follower missing imported snapshot for partition %d seq %d",
				shard.ErrNeedsCatchup, partID, ctrl.SnapSeq)
		}
		if meta.State == pebblepool.StateDeleted ||
			meta.OwnershipEpoch < uint64(ctrl.SnapEpoch) ||
			meta.AppliedPartitionSeq < uint64(ctrl.SnapSeq) {
			return fmt.Errorf("%w: follower snapshot incomplete for partition %d (have epoch=%d seq=%d, need epoch=%d seq=%d)",
				shard.ErrNeedsCatchup, partID, meta.OwnershipEpoch, meta.AppliedPartitionSeq, ctrl.SnapEpoch, ctrl.SnapSeq)
		}
		if ctrl.SnapDigest != 0 && meta.SnapDigest != ctrl.SnapDigest {
			return fmt.Errorf("%w: follower snapshot digest mismatch for partition %d (have 0x%x, need 0x%x)",
				shard.ErrNeedsCatchup, partID, meta.SnapDigest, ctrl.SnapDigest)
		}
		if ctrl.ColdLogDigest != 0 && coldLogDigestFn != nil {
			if gotCLDigest := coldLogDigestFn(); gotCLDigest != ctrl.ColdLogDigest {
				return fmt.Errorf("%w: follower coldlog digest mismatch for partition %d (have 0x%x, need 0x%x)",
					shard.ErrNeedsCatchup, partID, gotCLDigest, ctrl.ColdLogDigest)
			}
		}
		return nil
	}
	if hasPart {
		if meta.State != pebblepool.StateDeleted &&
			(meta.AppliedPartitionSeq > 0 ||
				(meta.OwnershipEpoch > 0 && meta.OwnershipEpoch < uint64(ctrl.SnapEpoch)) ||
				(ctrl.SnapDigest != 0 && meta.SnapDigest != 0 && meta.SnapDigest != ctrl.SnapDigest)) {
			return fmt.Errorf("%w: follower holds stale local data for empty snap install on partition %d (have epoch=%d seq=%d digest=0x%x, snap epoch=%d digest=0x%x)",
				shard.ErrNeedsCatchup, partID, meta.OwnershipEpoch, meta.AppliedPartitionSeq, meta.SnapDigest, ctrl.SnapEpoch, ctrl.SnapDigest)
		}
		if ctrl.ColdLogDigest != 0 && coldLogDigestFn != nil {
			if gotCLDigest := coldLogDigestFn(); gotCLDigest != ctrl.ColdLogDigest {
				return fmt.Errorf("%w: follower holds stale coldlog segments for empty snap install on partition %d (have 0x%x, need 0x%x)",
					shard.ErrNeedsCatchup, partID, gotCLDigest, ctrl.ColdLogDigest)
			}
		}
	}
	return nil
}

func MapEpochErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, partition.ErrStaleOwnershipEpoch) {
		return wire.ErrPartStaleEpoch
	}
	if errors.Is(err, partition.ErrFutureOwnershipEpoch) {
		return wire.ErrPartFutureEpoch
	}
	return err
}

package cluster

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// partGroupMeta holds the shared partition registry, monotonic epoch caches,
// per-partition migration op-locks, and ranked serialization locks embedded by
// KVGroup, QueueGroup, and future RunGroup.
type partGroupMeta[P any] struct {
	// snapImportMu serializes group catchup snapshot exports (RLock) against
	// live partition snapshot imports (Lock).
	snapImportMu lockrank.RWMutex[lockrank.PartGroupSnapImport]

	// mu guards partitions, reclaimedBelow, cpActivatedEpochs, cpKnownEpochs,
	// and partOpLocks. Never held across engine, Pebble, coldlog, or WAL I/O.
	mu                lockrank.RWMutex[lockrank.PartGroupMu]
	partitions        map[partition.PartitionID]P
	reclaimedBelow    map[partition.PartitionID]partition.OwnershipEpoch
	cpActivatedEpochs map[partition.PartitionID]partition.OwnershipEpoch
	cpKnownEpochs     map[partition.PartitionID]partition.OwnershipEpoch
	partOpLocks       map[partition.PartitionID]*sync.Mutex

	// stageOrderMu serializes primary rt.Stage + applyQueue enqueue across
	// sibling partitions so applyQueue stays in strict ascending GroupLSN order.
	// Lock order: {KVQueue, QueueCommit, RunSprig} -> PartGroupStageOrder -> RuntimeStage.
	stageOrderMu lockrank.Mutex[lockrank.PartGroupStageOrder]

	// controlApplyMu serializes applyCommittedControlUpTo so concurrent
	// AdvanceCommit (under RuntimeStage) and Apply (under RuntimeApply) execute
	// in-memory control transitions in strict ascending GroupLSN order.
	// Lock order: RuntimeApply / RuntimeStage -> PartGroupControlApply -> PartGroupApplyQ -> PartGroupMu -> PartGroupPartMu.
	controlApplyMu lockrank.Mutex[lockrank.PartGroupControlApply]
}

func newPartGroupMeta[P any]() partGroupMeta[P] {
	return partGroupMeta[P]{
		partitions:        make(map[partition.PartitionID]P),
		reclaimedBelow:    make(map[partition.PartitionID]partition.OwnershipEpoch),
		cpActivatedEpochs: make(map[partition.PartitionID]partition.OwnershipEpoch),
		cpKnownEpochs:     make(map[partition.PartitionID]partition.OwnershipEpoch),
		partOpLocks:       make(map[partition.PartitionID]*sync.Mutex),
	}
}

func (m *partGroupMeta[P]) get(partID partition.PartitionID) (P, bool) {
	m.mu.RLock()
	p, ok := m.partitions[partID]
	m.mu.RUnlock()
	return p, ok
}

func (m *partGroupMeta[P]) set(partID partition.PartitionID, p P) {
	m.mu.Lock()
	if m.partitions == nil {
		m.partitions = make(map[partition.PartitionID]P)
	}
	m.partitions[partID] = p
	m.mu.Unlock()
}

func (m *partGroupMeta[P]) delete(partID partition.PartitionID) {
	m.mu.Lock()
	delete(m.partitions, partID)
	m.mu.Unlock()
}

func (m *partGroupMeta[P]) sortedSnapshot() []P {
	type entry struct {
		id partition.PartitionID
		p  P
	}
	m.mu.RLock()
	entries := make([]entry, 0, len(m.partitions))
	for id, p := range m.partitions {
		entries = append(entries, entry{id: id, p: p})
	}
	m.mu.RUnlock()
	slices.SortFunc(entries, func(a, b entry) int {
		if a.id < b.id {
			return -1
		}
		if a.id > b.id {
			return 1
		}
		return 0
	})
	out := make([]P, len(entries))
	for i := range entries {
		out[i] = entries[i].p
	}
	return out
}

func (m *partGroupMeta[P]) migMuFor(partID partition.PartitionID) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.partOpLocks == nil {
		m.partOpLocks = make(map[partition.PartitionID]*sync.Mutex)
	}
	mu := m.partOpLocks[partID]
	if mu == nil {
		mu = &sync.Mutex{}
		m.partOpLocks[partID] = mu
	}
	return mu
}

func (m *partGroupMeta[P]) reclaimedBelowFor(partID partition.PartitionID) partition.OwnershipEpoch {
	m.mu.RLock()
	ep := m.reclaimedBelow[partID]
	m.mu.RUnlock()
	return ep
}

func (m *partGroupMeta[P]) recordReclaimedBelow(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	if !partID.Valid() || !epoch.Valid() {
		return
	}
	m.mu.Lock()
	if m.reclaimedBelow == nil {
		m.reclaimedBelow = make(map[partition.PartitionID]partition.OwnershipEpoch)
	}
	if epoch > m.reclaimedBelow[partID] {
		m.reclaimedBelow[partID] = epoch
	}
	m.mu.Unlock()
}

func (m *partGroupMeta[P]) cpActivatedEpochFor(partID partition.PartitionID) partition.OwnershipEpoch {
	m.mu.RLock()
	ep := m.cpActivatedEpochs[partID]
	m.mu.RUnlock()
	return ep
}

func (m *partGroupMeta[P]) recordCPActivatedEpoch(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	if !partID.Valid() || !epoch.Valid() {
		return
	}
	m.mu.Lock()
	if m.cpActivatedEpochs == nil {
		m.cpActivatedEpochs = make(map[partition.PartitionID]partition.OwnershipEpoch)
	}
	if epoch > m.cpActivatedEpochs[partID] {
		m.cpActivatedEpochs[partID] = epoch
	}
	m.mu.Unlock()
}

func (m *partGroupMeta[P]) clearCPActivatedEpoch(partID partition.PartitionID) {
	m.mu.Lock()
	delete(m.cpActivatedEpochs, partID)
	m.mu.Unlock()
}

func (m *partGroupMeta[P]) cpKnownEpochFor(partID partition.PartitionID) partition.OwnershipEpoch {
	m.mu.RLock()
	ep := m.cpKnownEpochs[partID]
	m.mu.RUnlock()
	return ep
}

func (m *partGroupMeta[P]) recordCPKnownEpoch(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	if !partID.Valid() || !epoch.Valid() {
		return
	}
	m.mu.Lock()
	if m.cpKnownEpochs == nil {
		m.cpKnownEpochs = make(map[partition.PartitionID]partition.OwnershipEpoch)
	}
	if epoch > m.cpKnownEpochs[partID] {
		m.cpKnownEpochs[partID] = epoch
	}
	m.mu.Unlock()
}

func (m *partGroupMeta[P]) resetMaps() {
	m.mu.Lock()
	clear(m.reclaimedBelow)
	clear(m.cpActivatedEpochs)
	clear(m.cpKnownEpochs)
	m.mu.Unlock()
}

// markCPActivated records that the control plane durably committed
// OwnerActivated == true for (partID, epoch) on this group, returning the
// hosted partition (if present) and whether it transitioned into active state.
func (m *partGroupMeta[P]) markCPActivated(
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	stateOf func(P) *partLifecycleState,
) (part P, found bool, activatedNow bool) {
	if !partID.Valid() || !epoch.Valid() {
		return part, false, false
	}
	m.recordCPKnownEpoch(partID, epoch)
	m.recordCPActivatedEpoch(partID, epoch)
	p, ok := m.get(partID)
	if !ok {
		return part, false, false
	}
	st := stateOf(p)
	st.mu.Lock()
	if !st.reclaimed && !st.reclaimFencing && epoch > st.cpActivatedEpoch {
		st.cpActivatedEpoch = epoch
		st.stateGen.Add(1)
		activatedNow = st.active && !st.frozen && !st.freezeFencing
	}
	st.mu.Unlock()
	return p, true, activatedNow
}

// validateSnapInstallEligibility enforces monotonic epoch, reclaim, CP-known,
// CP-activated, non-active/non-frozen, and non-regressing SnapSeq guards before
// accepting a live migration snapshot chunk.
func (m *partGroupMeta[P]) validateSnapInstallEligibility(
	req PartSnapInstallReq,
	stateOf func(P) *partLifecycleState,
	curSeqOf func(P) partition.PartitionSeq,
) (existing P, hasExisting bool, existingGen uint64, err error) {
	if req.ExpectedEpoch < m.reclaimedBelowFor(req.PartitionID) {
		return existing, false, 0, ErrPartReclaimed
	}
	if req.ExpectedEpoch < m.cpKnownEpochFor(req.PartitionID) {
		return existing, false, 0, ErrPartStaleEpoch
	}
	if m.cpActivatedEpochFor(req.PartitionID) >= req.ExpectedEpoch {
		return existing, false, 0, ErrPartStaleEpoch
	}
	existing, hasExisting = m.get(req.PartitionID)
	if !hasExisting {
		return existing, false, 0, nil
	}
	st := stateOf(existing)
	st.mu.RLock()
	localEpoch := st.localEpoch
	active := st.active
	frozen := st.frozen
	freezeFencing := st.freezeFencing
	reclaimed := st.reclaimed
	reclaimFencing := st.reclaimFencing
	cpActivatedEpoch := st.cpActivatedEpoch
	committedSeq := st.committedSeq
	if !reclaimed {
		existingGen = st.stagingTargetGen
	}
	st.mu.RUnlock()

	if !reclaimed {
		if localEpoch > req.ExpectedEpoch ||
			active ||
			frozen ||
			freezeFencing ||
			reclaimFencing ||
			(localEpoch.Valid() && cpActivatedEpoch >= localEpoch) {
			return existing, false, 0, ErrPartStaleEpoch
		}
		if localEpoch == req.ExpectedEpoch {
			curSeq := committedSeq
			if curSeqOf != nil {
				if extra := curSeqOf(existing); extra > curSeq {
					curSeq = extra
				}
			}
			if req.SnapSeq < curSeq {
				return existing, false, 0, ErrPartStaleEpoch
			}
		}
	}
	return existing, true, existingGen, nil
}

type syncGroupTableHooks[P any] struct {
	groupID            uint32
	kind               ShardKind
	defaultPartID      func(groupID uint32) partition.PartitionID
	stateOf            func(P) *partLifecycleState
	skipCreateEpochGT1 func() bool
	ensurePartition    func(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, defaultActive bool, defaultCPActivatedEpoch partition.OwnershipEpoch) (P, bool, error)
	onCreated          func(p P, row PartitionRow)
	onBecameActive     func(p P)
	onDeactivated      func(p P)
}

// syncGroupPartitionsFromTable synchronizes hosted partitions and monotonic
// cpActivatedEpoch / cpKnownEpoch state from tbl for one ShardKind.
//
// Uses per-kind hasKindPartitions (not len(tbl.Partitions) == 0) so mixed-kind
// tables that only carry PartitionRows for another ShardKind still open this
// group's default partition when tbl.Shard(groupID) matches hooks.kind.
func syncGroupPartitionsFromTable[P any](meta *partGroupMeta[P], tbl *Table, hooks syncGroupTableHooks[P]) error {
	if tbl == nil {
		return nil
	}

	hasKindPartitions := false
	for _, row := range tbl.Partitions {
		if row.Kind == hooks.kind {
			hasKindPartitions = true
			if row.OwnershipEpoch.Valid() {
				meta.recordCPKnownEpoch(row.PartitionID, row.OwnershipEpoch)
			}
		}
	}

	if !hasKindPartitions {
		if sr, ok := tbl.Shard(hooks.groupID); ok && sr.Kind == hooks.kind {
			defaultID := hooks.defaultPartID(hooks.groupID)
			initEpoch := partition.OwnershipEpoch(1)
			if meta.reclaimedBelowFor(defaultID) > initEpoch {
				return nil
			}
			meta.recordCPKnownEpoch(defaultID, initEpoch)
			meta.recordCPActivatedEpoch(defaultID, initEpoch)
			created, ok, err := hooks.ensurePartition(context.Background(), defaultID, initEpoch, true, initEpoch)
			if errors.Is(err, ErrPartReclaimed) {
				return nil
			}
			if err != nil {
				return err
			}
			if ok {
				st := hooks.stateOf(created)
				st.mu.Lock()
				wasActive := st.active && !st.frozen && !st.freezeFencing && !st.reclaimed && !st.reclaimFencing && st.cpActivatedEpoch >= st.localEpoch
				if !st.reclaimed && !st.reclaimFencing {
					if initEpoch > st.cpActivatedEpoch {
						st.cpActivatedEpoch = initEpoch
						st.stateGen.Add(1)
					}
					if !st.active && !st.frozen && initEpoch == st.localEpoch {
						st.active = true
						st.stateGen.Add(1)
					}
				}
				nowActive := st.active && !st.frozen && !st.freezeFencing && !st.reclaimed && !st.reclaimFencing && st.cpActivatedEpoch >= st.localEpoch
				st.mu.Unlock()
				if !wasActive && nowActive && hooks.onBecameActive != nil {
					hooks.onBecameActive(created)
				} else if wasActive && !nowActive && hooks.onDeactivated != nil {
					hooks.onDeactivated(created)
				}
			}
		}
		return nil
	}

	rows := tbl.PartitionsForGroup(hooks.groupID)
	owned := make(map[partition.PartitionID]PartitionRow, len(rows))
	for _, row := range rows {
		if row.Kind != hooks.kind {
			continue
		}
		if row.OwnershipEpoch < meta.reclaimedBelowFor(row.PartitionID) {
			continue
		}
		owned[row.PartitionID] = row
		if row.OwnerActivated {
			meta.recordCPActivatedEpoch(row.PartitionID, row.OwnershipEpoch)
		}

		existing, hasExisting := meta.get(row.PartitionID)
		if !hasExisting {
			if row.OwnershipEpoch > 1 && hooks.skipCreateEpochGT1 != nil && hooks.skipCreateEpochGT1() {
				// Each epoch > 1 has control records in the group WAL. Creating
				// an empty partition at the table epoch on a follower would cause
				// it to skip those control records as stale and join in-sync
				// without the imported data.
				continue
			}
			var cpEp partition.OwnershipEpoch
			if row.OwnerActivated {
				cpEp = row.OwnershipEpoch
			}
			created, ok, err := hooks.ensurePartition(context.Background(), row.PartitionID, row.OwnershipEpoch, row.OwnerActivated, cpEp)
			if errors.Is(err, ErrPartReclaimed) {
				continue
			}
			if err != nil {
				return err
			}
			if ok && hooks.onCreated != nil {
				hooks.onCreated(created, row)
			}
			continue
		}

		st := hooks.stateOf(existing)
		st.mu.Lock()
		clearCachedCP := false
		becameActive := false
		deactivated := false
		if !st.reclaimed && !st.reclaimFencing {
			if row.OwnerActivated {
				wasActive := st.active && !st.frozen && !st.freezeFencing && st.cpActivatedEpoch >= st.localEpoch
				if row.OwnershipEpoch > st.cpActivatedEpoch {
					st.cpActivatedEpoch = row.OwnershipEpoch
					st.stateGen.Add(1)
				}
				if !st.active && !st.frozen && row.OwnershipEpoch == st.localEpoch {
					st.active = true
					st.stateGen.Add(1)
				}
				nowActive := st.active && !st.frozen && !st.freezeFencing && st.cpActivatedEpoch >= st.localEpoch
				becameActive = !wasActive && nowActive
			} else if row.OwnershipEpoch >= st.localEpoch {
				clearCachedCP = true
				if st.cpActivatedEpoch != 0 {
					st.cpActivatedEpoch = 0
					st.stateGen.Add(1)
					deactivated = true
				}
			}
		}
		st.mu.Unlock()
		if clearCachedCP {
			meta.clearCPActivatedEpoch(row.PartitionID)
		}
		if deactivated && hooks.onDeactivated != nil {
			hooks.onDeactivated(existing)
		} else if becameActive && hooks.onBecameActive != nil {
			hooks.onBecameActive(existing)
		}
	}

	// Deactivate CP-activation on any hosted partition no longer owned by this
	// group in tbl so sweeps/readers never touch non-owned copies and stale
	// cpActivatedEpochs entries do not carry over on bounce-back.
	for _, p := range meta.sortedSnapshot() {
		st := hooks.stateOf(p)
		if _, isOwned := owned[st.partID]; isOwned {
			continue
		}
		meta.clearCPActivatedEpoch(st.partID)
		st.mu.Lock()
		deactivated := false
		if st.cpActivatedEpoch != 0 {
			st.cpActivatedEpoch = 0
			st.stateGen.Add(1)
			deactivated = true
		}
		st.mu.Unlock()
		if deactivated && hooks.onDeactivated != nil {
			hooks.onDeactivated(p)
		}
	}
	return nil
}

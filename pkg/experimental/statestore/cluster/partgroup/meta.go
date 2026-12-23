package partgroup

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/topology"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/wire"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// Meta holds the shared partition registry, monotonic epoch caches,
// per-partition migration op-locks, and ranked serialization locks used by
// KVGroup, QueueGroup, and future RunGroup.
type Meta[P any] struct {
	// SnapImportMu serializes group catchup snapshot exports (RLock) against
	// live partition snapshot imports (Lock).
	SnapImportMu lockrank.RWMutex[lockrank.PartGroupSnapImport]

	// Mu guards Partitions, ReclaimedBelow, CPActivatedEpochs, CPKnownEpochs,
	// and partOpLocks. Never held across engine, Pebble, coldlog, or WAL I/O.
	Mu                lockrank.RWMutex[lockrank.PartGroupMu]
	Partitions        map[partition.PartitionID]P
	ReclaimedBelow    map[partition.PartitionID]partition.OwnershipEpoch
	CPActivatedEpochs map[partition.PartitionID]partition.OwnershipEpoch
	CPKnownEpochs     map[partition.PartitionID]partition.OwnershipEpoch
	partOpLocks       map[partition.PartitionID]*sync.Mutex

	// StageOrderMu serializes primary rt.Stage + applyQueue enqueue across
	// sibling partitions so applyQueue stays in strict ascending GroupLSN order.
	// Lock order: {KVQueue, QueueCommit, RunSprig} -> PartGroupStageOrder -> RuntimeStage.
	StageOrderMu lockrank.Mutex[lockrank.PartGroupStageOrder]

	// ControlApplyMu serializes applyCommittedControlUpTo so concurrent
	// AdvanceCommit (under RuntimeStage) and Apply (under RuntimeApply) execute
	// in-memory control transitions in strict ascending GroupLSN order.
	// Lock order: RuntimeApply / RuntimeStage -> PartGroupControlApply -> PartGroupApplyQ -> PartGroupMu -> PartGroupPartMu.
	ControlApplyMu lockrank.Mutex[lockrank.PartGroupControlApply]
}

func NewMeta[P any]() Meta[P] {
	return Meta[P]{
		Partitions:        make(map[partition.PartitionID]P),
		ReclaimedBelow:    make(map[partition.PartitionID]partition.OwnershipEpoch),
		CPActivatedEpochs: make(map[partition.PartitionID]partition.OwnershipEpoch),
		CPKnownEpochs:     make(map[partition.PartitionID]partition.OwnershipEpoch),
		partOpLocks:       make(map[partition.PartitionID]*sync.Mutex),
	}
}

func (m *Meta[P]) Get(partID partition.PartitionID) (P, bool) {
	m.Mu.RLock()
	p, ok := m.Partitions[partID]
	m.Mu.RUnlock()
	return p, ok
}

func (m *Meta[P]) Set(partID partition.PartitionID, p P) {
	m.Mu.Lock()
	if m.Partitions == nil {
		m.Partitions = make(map[partition.PartitionID]P)
	}
	m.Partitions[partID] = p
	m.Mu.Unlock()
}

func (m *Meta[P]) Delete(partID partition.PartitionID) {
	m.Mu.Lock()
	delete(m.Partitions, partID)
	m.Mu.Unlock()
}

func (m *Meta[P]) SortedSnapshot() []P {
	type entry struct {
		id partition.PartitionID
		p  P
	}
	m.Mu.RLock()
	entries := make([]entry, 0, len(m.Partitions))
	for id, p := range m.Partitions {
		entries = append(entries, entry{id: id, p: p})
	}
	m.Mu.RUnlock()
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

func (m *Meta[P]) MigMuFor(partID partition.PartitionID) *sync.Mutex {
	m.Mu.Lock()
	defer m.Mu.Unlock()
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

func (m *Meta[P]) ReclaimedBelowFor(partID partition.PartitionID) partition.OwnershipEpoch {
	m.Mu.RLock()
	ep := m.ReclaimedBelow[partID]
	m.Mu.RUnlock()
	return ep
}

func (m *Meta[P]) RecordReclaimedBelow(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	if !partID.Valid() || !epoch.Valid() {
		return
	}
	m.Mu.Lock()
	if m.ReclaimedBelow == nil {
		m.ReclaimedBelow = make(map[partition.PartitionID]partition.OwnershipEpoch)
	}
	if epoch > m.ReclaimedBelow[partID] {
		m.ReclaimedBelow[partID] = epoch
	}
	m.Mu.Unlock()
}

func (m *Meta[P]) CPActivatedEpochFor(partID partition.PartitionID) partition.OwnershipEpoch {
	m.Mu.RLock()
	ep := m.CPActivatedEpochs[partID]
	m.Mu.RUnlock()
	return ep
}

func (m *Meta[P]) RecordCPActivatedEpoch(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	if !partID.Valid() || !epoch.Valid() {
		return
	}
	m.Mu.Lock()
	if m.CPActivatedEpochs == nil {
		m.CPActivatedEpochs = make(map[partition.PartitionID]partition.OwnershipEpoch)
	}
	if epoch > m.CPActivatedEpochs[partID] {
		m.CPActivatedEpochs[partID] = epoch
	}
	m.Mu.Unlock()
}

func (m *Meta[P]) ClearCPActivatedEpoch(partID partition.PartitionID) {
	m.Mu.Lock()
	delete(m.CPActivatedEpochs, partID)
	m.Mu.Unlock()
}

func (m *Meta[P]) CPKnownEpochFor(partID partition.PartitionID) partition.OwnershipEpoch {
	m.Mu.RLock()
	ep := m.CPKnownEpochs[partID]
	m.Mu.RUnlock()
	return ep
}

func (m *Meta[P]) RecordCPKnownEpoch(partID partition.PartitionID, epoch partition.OwnershipEpoch) {
	if !partID.Valid() || !epoch.Valid() {
		return
	}
	m.Mu.Lock()
	if m.CPKnownEpochs == nil {
		m.CPKnownEpochs = make(map[partition.PartitionID]partition.OwnershipEpoch)
	}
	if epoch > m.CPKnownEpochs[partID] {
		m.CPKnownEpochs[partID] = epoch
	}
	m.Mu.Unlock()
}

func (m *Meta[P]) ResetMaps() {
	m.Mu.Lock()
	clear(m.ReclaimedBelow)
	clear(m.CPActivatedEpochs)
	clear(m.CPKnownEpochs)
	m.Mu.Unlock()
}

// MarkCPActivated records that the control plane durably committed
// OwnerActivated == true for (partID, epoch) on this group, returning the
// hosted partition (if present) and whether it transitioned into active state.
func (m *Meta[P]) MarkCPActivated(
	partID partition.PartitionID,
	epoch partition.OwnershipEpoch,
	stateOf func(P) *LifecycleState,
) (part P, found bool, activatedNow bool) {
	if !partID.Valid() || !epoch.Valid() {
		return part, false, false
	}
	m.RecordCPKnownEpoch(partID, epoch)
	m.RecordCPActivatedEpoch(partID, epoch)
	p, ok := m.Get(partID)
	if !ok {
		return part, false, false
	}
	st := stateOf(p)
	st.Mu.Lock()
	if !st.Reclaimed && !st.ReclaimFencing && epoch > st.CPActivatedEpoch {
		st.CPActivatedEpoch = epoch
		st.StateGen.Add(1)
		activatedNow = st.Active && !st.Frozen && !st.FreezeFencing
	}
	st.Mu.Unlock()
	return p, true, activatedNow
}

// ValidateSnapInstallEligibility enforces monotonic epoch, reclaim, CP-known,
// CP-activated, non-active/non-frozen, and non-regressing SnapSeq guards before
// accepting a live migration snapshot chunk.
func (m *Meta[P]) ValidateSnapInstallEligibility(
	req wire.PartSnapInstallReq,
	stateOf func(P) *LifecycleState,
	curSeqOf func(P) partition.PartitionSeq,
) (existing P, hasExisting bool, existingGen uint64, err error) {
	if req.ExpectedEpoch < m.ReclaimedBelowFor(req.PartitionID) {
		return existing, false, 0, wire.ErrPartReclaimed
	}
	if req.ExpectedEpoch < m.CPKnownEpochFor(req.PartitionID) {
		return existing, false, 0, wire.ErrPartStaleEpoch
	}
	if m.CPActivatedEpochFor(req.PartitionID) >= req.ExpectedEpoch {
		return existing, false, 0, wire.ErrPartStaleEpoch
	}
	existing, hasExisting = m.Get(req.PartitionID)
	if !hasExisting {
		return existing, false, 0, nil
	}
	st := stateOf(existing)
	st.Mu.RLock()
	localEpoch := st.LocalEpoch
	active := st.Active
	frozen := st.Frozen
	freezeFencing := st.FreezeFencing
	reclaimed := st.Reclaimed
	reclaimFencing := st.ReclaimFencing
	cpActivatedEpoch := st.CPActivatedEpoch
	committedSeq := st.CommittedSeq
	if !reclaimed {
		existingGen = st.StagingTargetGen
	}
	st.Mu.RUnlock()

	if !reclaimed {
		if localEpoch > req.ExpectedEpoch ||
			active ||
			frozen ||
			freezeFencing ||
			reclaimFencing ||
			(localEpoch.Valid() && cpActivatedEpoch >= localEpoch) {
			return existing, false, 0, wire.ErrPartStaleEpoch
		}
		if localEpoch == req.ExpectedEpoch {
			curSeq := committedSeq
			if curSeqOf != nil {
				if extra := curSeqOf(existing); extra > curSeq {
					curSeq = extra
				}
			}
			if req.SnapSeq < curSeq {
				return existing, false, 0, wire.ErrPartStaleEpoch
			}
		}
	}
	return existing, true, existingGen, nil
}

// SyncTableHooks parameterizes SyncPartitionsFromTable for one partition group
// implementation (KVGroup, QueueGroup, or future RunGroup).
type SyncTableHooks[P any] struct {
	GroupID            uint32
	Kind               topology.ShardKind
	DefaultPartID      func(groupID uint32) partition.PartitionID
	StateOf            func(P) *LifecycleState
	SkipCreateEpochGT1 func() bool
	EnsurePartition    func(ctx context.Context, partID partition.PartitionID, epoch partition.OwnershipEpoch, defaultActive bool, defaultCPActivatedEpoch partition.OwnershipEpoch) (P, bool, error)
	OnCreated          func(p P, row topology.PartitionRow)
	OnBecameActive     func(p P)
	OnDeactivated      func(p P)
}

// SyncPartitionsFromTable synchronizes hosted partitions and monotonic
// CPActivatedEpoch / CPKnownEpoch state from tbl for one ShardKind.
//
// Uses per-kind hasKindPartitions (not len(tbl.Partitions) == 0) so mixed-kind
// tables that only carry PartitionRows for another ShardKind still open this
// group's default partition when tbl.Shard(groupID) matches hooks.Kind.
func SyncPartitionsFromTable[P any](meta *Meta[P], tbl *topology.Table, hooks SyncTableHooks[P]) error {
	if tbl == nil {
		return nil
	}

	hasKindPartitions := false
	for _, row := range tbl.Partitions {
		if row.Kind == hooks.Kind {
			hasKindPartitions = true
			if row.OwnershipEpoch.Valid() {
				meta.RecordCPKnownEpoch(row.PartitionID, row.OwnershipEpoch)
			}
		}
	}

	if !hasKindPartitions {
		if sr, ok := tbl.Shard(hooks.GroupID); ok && sr.Kind == hooks.Kind {
			defaultID := hooks.DefaultPartID(hooks.GroupID)
			initEpoch := partition.OwnershipEpoch(1)
			if meta.ReclaimedBelowFor(defaultID) > initEpoch {
				return nil
			}
			meta.RecordCPKnownEpoch(defaultID, initEpoch)
			meta.RecordCPActivatedEpoch(defaultID, initEpoch)
			created, ok, err := hooks.EnsurePartition(context.Background(), defaultID, initEpoch, true, initEpoch)
			if errors.Is(err, wire.ErrPartReclaimed) {
				return nil
			}
			if err != nil {
				return err
			}
			if ok {
				st := hooks.StateOf(created)
				st.Mu.Lock()
				wasActive := st.Active && !st.Frozen && !st.FreezeFencing && !st.Reclaimed && !st.ReclaimFencing && st.CPActivatedEpoch >= st.LocalEpoch
				if !st.Reclaimed && !st.ReclaimFencing {
					if initEpoch > st.CPActivatedEpoch {
						st.CPActivatedEpoch = initEpoch
						st.StateGen.Add(1)
					}
					if !st.Active && !st.Frozen && initEpoch == st.LocalEpoch {
						st.Active = true
						st.StateGen.Add(1)
					}
				}
				nowActive := st.Active && !st.Frozen && !st.FreezeFencing && !st.Reclaimed && !st.ReclaimFencing && st.CPActivatedEpoch >= st.LocalEpoch
				st.Mu.Unlock()
				if !wasActive && nowActive && hooks.OnBecameActive != nil {
					hooks.OnBecameActive(created)
				} else if wasActive && !nowActive && hooks.OnDeactivated != nil {
					hooks.OnDeactivated(created)
				}
			}
		}
		return nil
	}

	rows := tbl.PartitionsForGroup(hooks.GroupID)
	owned := make(map[partition.PartitionID]topology.PartitionRow, len(rows))
	for _, row := range rows {
		if row.Kind != hooks.Kind {
			continue
		}
		if row.OwnershipEpoch < meta.ReclaimedBelowFor(row.PartitionID) {
			continue
		}
		owned[row.PartitionID] = row
		if row.OwnerActivated {
			meta.RecordCPActivatedEpoch(row.PartitionID, row.OwnershipEpoch)
		}

		existing, hasExisting := meta.Get(row.PartitionID)
		if !hasExisting {
			if row.OwnershipEpoch > 1 && hooks.SkipCreateEpochGT1 != nil && hooks.SkipCreateEpochGT1() {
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
			created, ok, err := hooks.EnsurePartition(context.Background(), row.PartitionID, row.OwnershipEpoch, row.OwnerActivated, cpEp)
			if errors.Is(err, wire.ErrPartReclaimed) {
				continue
			}
			if err != nil {
				return err
			}
			if ok && hooks.OnCreated != nil {
				hooks.OnCreated(created, row)
			}
			continue
		}

		st := hooks.StateOf(existing)
		st.Mu.Lock()
		clearCachedCP := false
		becameActive := false
		deactivated := false
		if !st.Reclaimed && !st.ReclaimFencing {
			if row.OwnerActivated {
				wasActive := st.Active && !st.Frozen && !st.FreezeFencing && st.CPActivatedEpoch >= st.LocalEpoch
				if row.OwnershipEpoch > st.CPActivatedEpoch {
					st.CPActivatedEpoch = row.OwnershipEpoch
					st.StateGen.Add(1)
				}
				if !st.Active && !st.Frozen && row.OwnershipEpoch == st.LocalEpoch {
					st.Active = true
					st.StateGen.Add(1)
				}
				nowActive := st.Active && !st.Frozen && !st.FreezeFencing && st.CPActivatedEpoch >= st.LocalEpoch
				becameActive = !wasActive && nowActive
			} else if row.OwnershipEpoch >= st.LocalEpoch {
				clearCachedCP = true
				if st.CPActivatedEpoch != 0 {
					st.CPActivatedEpoch = 0
					st.StateGen.Add(1)
					deactivated = true
				}
			}
		}
		st.Mu.Unlock()
		if clearCachedCP {
			meta.ClearCPActivatedEpoch(row.PartitionID)
		}
		if deactivated && hooks.OnDeactivated != nil {
			hooks.OnDeactivated(existing)
		} else if becameActive && hooks.OnBecameActive != nil {
			hooks.OnBecameActive(existing)
		}
	}

	// Deactivate CP-activation on any hosted partition no longer owned by this
	// group in tbl so sweeps/readers never touch non-owned copies and stale
	// CPActivatedEpochs entries do not carry over on bounce-back.
	for _, p := range meta.SortedSnapshot() {
		st := hooks.StateOf(p)
		if _, isOwned := owned[st.PartID]; isOwned {
			continue
		}
		meta.ClearCPActivatedEpoch(st.PartID)
		st.Mu.Lock()
		deactivated := false
		if st.CPActivatedEpoch != 0 {
			st.CPActivatedEpoch = 0
			st.StateGen.Add(1)
			deactivated = true
		}
		st.Mu.Unlock()
		if deactivated && hooks.OnDeactivated != nil {
			hooks.OnDeactivated(p)
		}
	}
	return nil
}

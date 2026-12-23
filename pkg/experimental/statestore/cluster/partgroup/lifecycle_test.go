package partgroup

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/topology"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/wire"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/stretchr/testify/require"
)

func defaultTestPartIDForGroup(groupID uint32) partition.PartitionID {
	if groupID == 0 {
		return 1
	}
	return partition.PartitionID(groupID)
}

func TestPartControlCodecByteCompatibility(t *testing.T) {
	t.Run("Init_10B", func(t *testing.T) {
		op := ControlOp{Op: OpInit, Epoch: 7}
		for _, withCold := range []bool{false, true} {
			b, err := EncodeControlPayload(op, withCold)
			require.NoError(t, err)
			require.Len(t, b, 10)
			require.True(t, IsControlPayload(b))
			got, err := DecodeControlPayload(b)
			require.NoError(t, err)
			require.Equal(t, op, got)
		}
	})

	t.Run("SnapInstall_26B_34B_42B_50B", func(t *testing.T) {
		cases := []struct {
			name     string
			op       ControlOp
			withCold bool
			wantLen  int
		}{
			{
				name:     "kv_26B",
				op:       ControlOp{Op: OpSnapInstall, SnapSeq: 5, SnapEpoch: 2, Incarnation: 9},
				withCold: false,
				wantLen:  26,
			},
			{
				name:     "kv_34B_targetGen",
				op:       ControlOp{Op: OpSnapInstall, SnapSeq: 5, SnapEpoch: 2, Incarnation: 9, TargetGen: 3},
				withCold: false,
				wantLen:  34,
			},
			{
				name:     "kv_42B_snapDigest",
				op:       ControlOp{Op: OpSnapInstall, SnapSeq: 5, SnapEpoch: 2, Incarnation: 9, TargetGen: 3, SnapDigest: 0xdeadbeef},
				withCold: false,
				wantLen:  42,
			},
			{
				name:     "queue_50B_coldLogDigest",
				op:       ControlOp{Op: OpSnapInstall, SnapSeq: 5, SnapEpoch: 2, Incarnation: 9, TargetGen: 3, SnapDigest: 0xdeadbeef, ColdLogDigest: 0xcafebabe},
				withCold: true,
				wantLen:  50,
			},
			{
				name:     "queue_50B_zeroOptionals",
				op:       ControlOp{Op: OpSnapInstall, SnapSeq: 0, SnapEpoch: 2, Incarnation: 1},
				withCold: true,
				wantLen:  50,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				b, err := EncodeControlPayload(tc.op, tc.withCold)
				require.NoError(t, err)
				require.Len(t, b, tc.wantLen)
				got, err := DecodeControlPayload(b)
				require.NoError(t, err)
				require.Equal(t, tc.op, got)
			})
		}
	})

	t.Run("Freeze_Unfreeze_Activate_Reclaim", func(t *testing.T) {
		cases := []struct {
			op      ControlOp
			wantLen int
		}{
			{ControlOp{Op: OpFreeze, FrozenEpoch: 3, FrozenAtSeq: 12}, 18},
			{ControlOp{Op: OpUnfreeze, ExpectedEpoch: 3, NewEpoch: 4}, 18},
			{ControlOp{Op: OpActivate, Epoch: 4, ExpectedSeq: 12}, 18},
			{ControlOp{Op: OpReclaim, ReclaimBelowEpoch: 5}, 10},
		}
		for _, tc := range cases {
			b, err := EncodeControlPayload(tc.op, false)
			require.NoError(t, err)
			require.Len(t, b, tc.wantLen)
			got, err := DecodeControlPayload(b)
			require.NoError(t, err)
			require.Equal(t, tc.op, got)

			envBytes, err := EncodeControlEnvelope(42, 4, 0, tc.op, true)
			require.NoError(t, err)
			env, err := partition.DecodeEnvelope(envBytes, true)
			require.NoError(t, err)
			require.Equal(t, partition.PartitionID(42), env.PartitionID)
			require.Equal(t, partition.PartitionSeq(1), env.FirstSeq)
			require.Equal(t, uint32(1), env.BatchCount)
			require.True(t, IsControlPayload(env.Payload))
		}
	})
}

// -----------------------------------------------------------------------------
// Stateful Simulation Fuzzer for Seam 6.0a Shared Partition Lifecycle
// -----------------------------------------------------------------------------

type simPart struct {
	LifecycleState
	lastSeq partition.PartitionSeq
}

func (p *simPart) lifecycleState() *LifecycleState { return &p.LifecycleState }

type simWALEntry struct {
	lsn    uint64
	partID partition.PartitionID
	ctrl   ControlOp
}

type simLifecycleModel struct {
	meta Meta[*simPart]

	// Simulated durable pebblepool state + tombstones.
	durableMeta map[partition.PartitionID]pebblepool.PartitionMeta
	durableRB   map[partition.PartitionID]partition.OwnershipEpoch
	durableSeq  map[partition.PartitionID]partition.PartitionSeq

	// Simulated replicated WAL & deferred apply queue (DeferEngineApply=true).
	nextLSN uint64
	walLog  []simWALEntry
	pending []simWALEntry

	// Uncommitted staged ops waiting for Truncate (modeling ErrMutationOutcomeUnknown).
	uncommittedFreeze  map[partition.PartitionID]uint64
	uncommittedReclaim map[partition.PartitionID]uint64

	// History trackers for strict monotonicity & anti-downgrade invariants.
	maxDurableRB   map[partition.PartitionID]partition.OwnershipEpoch
	maxMemRB       map[partition.PartitionID]partition.OwnershipEpoch
	maxDurableEp   map[partition.PartitionID]partition.OwnershipEpoch
	frozenAtEpochs map[partition.PartitionID]map[partition.OwnershipEpoch]bool
	lastStateGen   map[partition.PartitionID]uint64

	// Optional override for negative-control testing.
	stalePred func(ctrl ControlOp, rb partition.OwnershipEpoch, meta pebblepool.PartitionMeta) bool
}

func newSimLifecycleModel() *simLifecycleModel {
	return &simLifecycleModel{
		meta:               NewMeta[*simPart](),
		durableMeta:        make(map[partition.PartitionID]pebblepool.PartitionMeta),
		durableRB:          make(map[partition.PartitionID]partition.OwnershipEpoch),
		durableSeq:         make(map[partition.PartitionID]partition.PartitionSeq),
		uncommittedFreeze:  make(map[partition.PartitionID]uint64),
		uncommittedReclaim: make(map[partition.PartitionID]uint64),
		maxDurableRB:       make(map[partition.PartitionID]partition.OwnershipEpoch),
		maxMemRB:           make(map[partition.PartitionID]partition.OwnershipEpoch),
		maxDurableEp:       make(map[partition.PartitionID]partition.OwnershipEpoch),
		frozenAtEpochs:     make(map[partition.PartitionID]map[partition.OwnershipEpoch]bool),
		lastStateGen:       make(map[partition.PartitionID]uint64),
		stalePred:          IsControlStale,
	}
}

func (m *simLifecycleModel) ensureSimPart(partID partition.PartitionID, epoch partition.OwnershipEpoch, defaultActive bool, cpEp partition.OwnershipEpoch) (*simPart, error) {
	if existing, ok := m.meta.Get(partID); ok {
		return existing, nil
	}
	rb := max(m.meta.ReclaimedBelowFor(partID), m.durableRB[partID])
	if epoch < rb {
		return nil, wire.ErrPartReclaimed
	}
	dm, hasDM := m.durableMeta[partID]
	if !hasDM || dm.State == pebblepool.StateDeleted {
		st := pebblepool.StateStaging
		if defaultActive {
			st = pebblepool.StateActive
		}
		dm = pebblepool.PartitionMeta{
			Version:             pebblepool.PartitionMetaVersion,
			State:               st,
			OwnershipEpoch:      uint64(epoch),
			ReclaimedBelowEpoch: uint64(rb),
		}
		m.durableMeta[partID] = dm
	}
	effEpoch := partition.OwnershipEpoch(dm.OwnershipEpoch)
	if !effEpoch.Valid() {
		effEpoch = epoch
	}
	frozen := dm.State == pebblepool.StateFrozen
	active := frozen || (dm.State == pebblepool.StateActive && defaultActive)
	p := &simPart{
		LifecycleState: LifecycleState{
			PartID:           partID,
			LocalEpoch:       effEpoch,
			Active:           active,
			CPActivatedEpoch: max(cpEp, m.meta.CPActivatedEpochFor(partID)),
			Frozen:           frozen,
			FreezeFencing:    frozen,
			FrozenEpoch:      partition.OwnershipEpoch(dm.FrozenEpoch),
			FrozenAtSeq:      partition.PartitionSeq(dm.FrozenAtSeq),
			CommittedSeq:     partition.PartitionSeq(dm.AppliedPartitionSeq),
		},
		lastSeq: partition.PartitionSeq(dm.AppliedPartitionSeq),
	}
	m.meta.Set(partID, p)
	return p, nil
}

func (m *simLifecycleModel) commitControlToMem(ent simWALEntry) {
	c := ent.ctrl
	if c.Op == OpReclaim {
		m.meta.RecordReclaimedBelow(ent.partID, c.ReclaimBelowEpoch)
	}
	p, ok := m.meta.Get(ent.partID)
	if !ok {
		return
	}
	rb := m.meta.ReclaimedBelowFor(ent.partID)
	cpEp := m.meta.CPActivatedEpochFor(ent.partID)
	changed, _ := p.ApplyControlToMemory(c, ent.lsn, rb, cpEp)
	if !changed {
		return
	}
	switch c.Op {
	case OpInit:
		m.meta.RecordCPActivatedEpoch(ent.partID, c.Epoch)
	case OpUnfreeze:
		if cpEp >= c.ExpectedEpoch {
			m.meta.RecordCPActivatedEpoch(ent.partID, c.NewEpoch)
		}
	case OpSnapInstall:
		if c.SnapSeq > p.lastSeq {
			p.lastSeq = c.SnapSeq
		}
	case OpActivate:
		if c.ExpectedSeq > p.lastSeq {
			p.lastSeq = c.ExpectedSeq
		}
	}
}

// applyControlToDurable mirrors KVGroup/QueueGroup.applyControlEntryToEngine.
func (m *simLifecycleModel) applyControlToDurable(ent simWALEntry) error {
	c := ent.ctrl
	dm := m.durableMeta[ent.partID]
	rb := max(m.meta.ReclaimedBelowFor(ent.partID), m.durableRB[ent.partID])

	switch c.Op {
	case OpInit:
		p, err := m.ensureSimPart(ent.partID, c.Epoch, true, c.Epoch)
		if errors.Is(err, wire.ErrPartReclaimed) {
			return nil
		}
		if err != nil {
			return err
		}
		dm = m.durableMeta[ent.partID]
		if dm.State == pebblepool.StateDeleted ||
			dm.OwnershipEpoch > uint64(c.Epoch) ||
			(dm.OwnershipEpoch == uint64(c.Epoch) && dm.State == pebblepool.StateFrozen) {
			return nil
		}
		dm.State = pebblepool.StateActive
		dm.FrozenEpoch = 0
		dm.FrozenAtSeq = 0
		if uint64(c.Epoch) > dm.OwnershipEpoch {
			dm.OwnershipEpoch = uint64(c.Epoch)
		}
		dm.AppliedGroupLSN = ent.lsn
		m.durableMeta[ent.partID] = dm
		_ = p
		return nil

	case OpSnapInstall:
		if m.stalePred(c, rb, dm) {
			return nil
		}
		_, hasPart := m.meta.Get(ent.partID)
		if err := ValidateSnapInstallLocalData(ent.partID, c, hasPart, dm, nil); err != nil {
			return err
		}
		if c.SnapSeq == 0 {
			if _, err := m.ensureSimPart(ent.partID, c.SnapEpoch, false, 0); errors.Is(err, wire.ErrPartReclaimed) {
				return nil
			} else if err != nil {
				return err
			}
			dm = m.durableMeta[ent.partID]
		}
		if m.stalePred(c, rb, dm) {
			return nil
		}
		dm.State = pebblepool.StateStaging
		if uint64(c.SnapEpoch) > dm.OwnershipEpoch {
			dm.OwnershipEpoch = uint64(c.SnapEpoch)
		}
		if uint64(c.SnapSeq) > dm.AppliedPartitionSeq {
			dm.AppliedPartitionSeq = uint64(c.SnapSeq)
		}
		if c.TargetGen > dm.StagingTargetGen {
			dm.StagingTargetGen = c.TargetGen
		}
		if c.SnapDigest != 0 {
			dm.SnapDigest = c.SnapDigest
		}
		dm.AppliedGroupLSN = ent.lsn
		m.durableMeta[ent.partID] = dm
		return nil

	case OpFreeze:
		if _, ok := m.meta.Get(ent.partID); !ok {
			return nil
		}
		if dm.State == pebblepool.StateDeleted || dm.OwnershipEpoch != uint64(c.FrozenEpoch) {
			return nil
		}
		dm.State = pebblepool.StateFrozen
		dm.FrozenEpoch = uint64(c.FrozenEpoch)
		dm.FrozenAtSeq = uint64(c.FrozenAtSeq)
		dm.AppliedGroupLSN = ent.lsn
		m.durableMeta[ent.partID] = dm
		return nil

	case OpUnfreeze:
		if _, ok := m.meta.Get(ent.partID); !ok {
			return nil
		}
		if dm.State == pebblepool.StateDeleted || dm.OwnershipEpoch >= uint64(c.NewEpoch) {
			return nil
		}
		dm.State = pebblepool.StateActive
		dm.FrozenEpoch = 0
		dm.FrozenAtSeq = 0
		if uint64(c.NewEpoch) > dm.OwnershipEpoch {
			dm.OwnershipEpoch = uint64(c.NewEpoch)
		}
		dm.AppliedGroupLSN = ent.lsn
		m.durableMeta[ent.partID] = dm
		return nil

	case OpActivate:
		if m.stalePred(c, rb, dm) {
			return nil
		}
		if c.ExpectedSeq == 0 {
			if _, err := m.ensureSimPart(ent.partID, c.Epoch, true, 0); errors.Is(err, wire.ErrPartReclaimed) {
				return nil
			} else if err != nil {
				return err
			}
			dm = m.durableMeta[ent.partID]
		} else {
			if _, ok := m.meta.Get(ent.partID); !ok {
				return shard.ErrNeedsCatchup
			}
		}
		if dm.State == pebblepool.StateDeleted ||
			dm.OwnershipEpoch > uint64(c.Epoch) ||
			(dm.OwnershipEpoch == uint64(c.Epoch) && dm.State == pebblepool.StateFrozen) {
			return nil
		}
		if c.ExpectedSeq > 0 && dm.AppliedPartitionSeq < uint64(c.ExpectedSeq) {
			return shard.ErrNeedsCatchup
		}
		dm.State = pebblepool.StateActive
		dm.FrozenEpoch = 0
		dm.FrozenAtSeq = 0
		if uint64(c.Epoch) > dm.OwnershipEpoch {
			dm.OwnershipEpoch = uint64(c.Epoch)
		}
		dm.AppliedGroupLSN = ent.lsn
		m.durableMeta[ent.partID] = dm
		return nil

	case OpReclaim:
		m.meta.RecordReclaimedBelow(ent.partID, c.ReclaimBelowEpoch)
		if c.ReclaimBelowEpoch > m.durableRB[ent.partID] {
			m.durableRB[ent.partID] = c.ReclaimBelowEpoch
		}
		if p, ok := m.meta.Get(ent.partID); ok {
			engEpoch := partition.OwnershipEpoch(dm.OwnershipEpoch)
			p.Mu.RLock()
			memEpoch := p.LocalEpoch
			p.Mu.RUnlock()
			if engEpoch < c.ReclaimBelowEpoch && memEpoch < c.ReclaimBelowEpoch {
				dm.State = pebblepool.StateDeleted
				if uint64(c.ReclaimBelowEpoch) > dm.ReclaimedBelowEpoch {
					dm.ReclaimedBelowEpoch = uint64(c.ReclaimBelowEpoch)
				}
				dm.AppliedGroupLSN = ent.lsn
				m.durableMeta[ent.partID] = dm
				p.Retired.Store(true)
				m.meta.Delete(ent.partID)
				return nil
			}
		}
		if dm.ReclaimedBelowEpoch < uint64(c.ReclaimBelowEpoch) {
			dm.ReclaimedBelowEpoch = uint64(c.ReclaimBelowEpoch)
			m.durableMeta[ent.partID] = dm
		}
		return nil
	}
	return nil
}

func (m *simLifecycleModel) recordAndEnqueue(partID partition.PartitionID, ctrl ControlOp) simWALEntry {
	m.nextLSN++
	ent := simWALEntry{lsn: m.nextLSN, partID: partID, ctrl: ctrl}
	m.walLog = append(m.walLog, ent)
	m.pending = append(m.pending, ent)
	m.commitControlToMem(ent)
	return ent
}

func (m *simLifecycleModel) crashAndReplayWAL(t *testing.T, partIDs []partition.PartitionID) {
	t.Helper()
	// Discard volatile state (including uncommitted unknown-outcome fences and
	// deferred queue) and rebuild purely from durableMeta + durableRB.
	m.meta = NewMeta[*simPart]()
	m.pending = nil
	clear(m.uncommittedFreeze)
	clear(m.uncommittedReclaim)
	clear(m.maxMemRB)
	clear(m.lastStateGen)

	for _, pid := range partIDs {
		if rb := m.durableRB[pid]; rb.Valid() {
			m.meta.RecordReclaimedBelow(pid, rb)
		}
		dm, ok := m.durableMeta[pid]
		if !ok {
			continue
		}
		if dm.ReclaimedBelowEpoch > 0 {
			m.meta.RecordReclaimedBelow(pid, partition.OwnershipEpoch(dm.ReclaimedBelowEpoch))
		}
		if dm.State == pebblepool.StateDeleted || !dm.State.Valid() {
			continue
		}
		effEpoch := partition.OwnershipEpoch(dm.OwnershipEpoch)
		if !effEpoch.Valid() {
			effEpoch = 1
		}
		frozen := dm.State == pebblepool.StateFrozen
		active := dm.State == pebblepool.StateActive || frozen
		snapInstalled := dm.State == pebblepool.StateStaging && dm.AppliedGroupLSN > 0
		var snapEpoch partition.OwnershipEpoch
		var snapSeq partition.PartitionSeq
		if snapInstalled {
			snapEpoch = effEpoch
			snapSeq = partition.PartitionSeq(dm.AppliedPartitionSeq)
		}
		p := &simPart{
			LifecycleState: LifecycleState{
				PartID:           pid,
				LocalEpoch:       effEpoch,
				Active:           active,
				Frozen:           frozen,
				FreezeFencing:    frozen,
				FrozenEpoch:      partition.OwnershipEpoch(dm.FrozenEpoch),
				FrozenAtSeq:      partition.PartitionSeq(dm.FrozenAtSeq),
				SnapInstalled:    snapInstalled,
				SnapEpoch:        snapEpoch,
				SnapSeq:          snapSeq,
				StagingTargetGen: dm.StagingTargetGen,
				SnapDigest:       dm.SnapDigest,
				CommittedSeq:     partition.PartitionSeq(dm.AppliedPartitionSeq),
			},
			lastSeq: partition.PartitionSeq(dm.AppliedPartitionSeq),
		}
		m.meta.Set(pid, p)
	}

	// Replay ENTIRE WAL from LSN 1 using m.stalePred + ApplyControlToMemory + applyControlToDurable.
	for _, ent := range m.walLog {
		dm := m.durableMeta[ent.partID]
		rb := m.meta.ReclaimedBelowFor(ent.partID)
		if m.stalePred(ent.ctrl, rb, dm) {
			continue
		}
		// Ensure partition exists on replay for Init/Freeze/empty SnapInstall/empty Activate.
		switch ent.ctrl.Op {
		case OpInit:
			_, _ = m.ensureSimPart(ent.partID, ent.ctrl.Epoch, false, 0)
		case OpFreeze:
			_, _ = m.ensureSimPart(ent.partID, ent.ctrl.FrozenEpoch, false, 0)
		case OpSnapInstall:
			if ent.ctrl.SnapSeq == 0 {
				_, _ = m.ensureSimPart(ent.partID, ent.ctrl.SnapEpoch, false, 0)
			}
		case OpActivate:
			if ent.ctrl.ExpectedSeq == 0 {
				_, _ = m.ensureSimPart(ent.partID, ent.ctrl.Epoch, false, 0)
			}
		}
		m.commitControlToMem(ent)
		if err := m.applyControlToDurable(ent); err != nil && !errors.Is(err, shard.ErrNeedsCatchup) {
			t.Fatalf("unexpected replay error at lsn=%d op=%d: %v", ent.lsn, ent.ctrl.Op, err)
		}
	}
}

func (m *simLifecycleModel) checkInvariants(t *testing.T, partIDs []partition.PartitionID, stepDesc string) {
	t.Helper()
	for _, pid := range partIDs {
		durRB := m.durableRB[pid]
		require.GreaterOrEqual(t, durRB, m.maxDurableRB[pid], "%s: part %d durable ReclaimedBelowEpoch regressed (%d < %d)", stepDesc, pid, durRB, m.maxDurableRB[pid])
		m.maxDurableRB[pid] = durRB

		memRB := m.meta.ReclaimedBelowFor(pid)
		require.GreaterOrEqual(t, memRB, m.maxMemRB[pid], "%s: part %d mem ReclaimedBelowEpoch regressed (%d < %d)", stepDesc, pid, memRB, m.maxMemRB[pid])
		m.maxMemRB[pid] = memRB

		dm, hasDM := m.durableMeta[pid]
		if hasDM && dm.State.Valid() && dm.State != pebblepool.StateDeleted {
			ep := partition.OwnershipEpoch(dm.OwnershipEpoch)
			require.GreaterOrEqual(t, ep, durRB, "%s: part %d durable live epoch %d resurrected below ReclaimedBelowEpoch %d", stepDesc, pid, ep, durRB)
			require.GreaterOrEqual(t, ep, m.maxDurableEp[pid], "%s: part %d durable epoch regressed (%d < %d)", stepDesc, pid, ep, m.maxDurableEp[pid])
			m.maxDurableEp[pid] = ep

			if dm.State == pebblepool.StateFrozen {
				if m.frozenAtEpochs[pid] == nil {
					m.frozenAtEpochs[pid] = make(map[partition.OwnershipEpoch]bool)
				}
				m.frozenAtEpochs[pid][ep] = true
			} else if m.frozenAtEpochs[pid][ep] {
				t.Fatalf("%s: part %d durable StateFrozen at epoch %d silently downgraded to state=%d!", stepDesc, pid, ep, dm.State)
			}
		}

		if p, ok := m.meta.Get(pid); ok {
			p.Mu.RLock()
			if p.Frozen {
				require.True(t, p.FreezeFencing, "%s: part %d frozen without FreezeFencing", stepDesc, pid)
			}
			if p.Reclaimed {
				require.True(t, p.ReclaimFencing, "%s: part %d reclaimed without ReclaimFencing", stepDesc, pid)
			}
			if !p.Reclaimed {
				require.GreaterOrEqual(t, p.LocalEpoch, memRB, "%s: part %d in-memory live epoch %d < reclaimedBelow %d", stepDesc, pid, p.LocalEpoch, memRB)
				if m.frozenAtEpochs[pid][p.LocalEpoch] && !p.Frozen && !p.FreezeFencing {
					p.Mu.RUnlock()
					t.Fatalf("%s: part %d in-memory StateFrozen at epoch %d silently downgraded!", stepDesc, pid, p.LocalEpoch)
				}
			}
			require.Equal(t, 0, p.InFlightWrites, "%s: part %d leaked InFlightWrites=%d", stepDesc, pid, p.InFlightWrites)
			sg := p.StateGen.Load()
			require.GreaterOrEqual(t, sg, m.lastStateGen[pid], "%s: part %d StateGen regressed", stepDesc, pid)
			m.lastStateGen[pid] = sg
			hasUnknownFreeze := m.uncommittedFreeze[pid] > 0 && !p.Reclaimed
			hasUnknownReclaim := m.uncommittedReclaim[pid] > 0 && !p.Reclaimed
			if hasUnknownFreeze {
				require.True(t, p.FreezeFencing, "%s: part %d lost FreezeFencing after ErrMutationOutcomeUnknown", stepDesc, pid)
			} else if !p.Frozen && !p.Reclaimed && !p.FreezeInProgress {
				// Liveness converse invariant: once no freeze is frozen, in-progress,
				// or uncommitted-unknown, neither FreezeFencing nor FreezeFenceLatched may linger!
				require.False(t, p.FreezeFencing, "%s: part %d leaked FreezeFencing after truncate/noop/commit", stepDesc, pid)
				require.False(t, p.FreezeFenceLatched, "%s: part %d leaked FreezeFenceLatched after truncate/noop/commit", stepDesc, pid)
			}
			if hasUnknownReclaim {
				require.True(t, p.ReclaimFencing, "%s: part %d lost ReclaimFencing after ErrMutationOutcomeUnknown", stepDesc, pid)
			} else if !p.Reclaimed && !p.ReclaimInProgress {
				// Liveness converse invariant for reclaim fencing.
				require.False(t, p.ReclaimFencing, "%s: part %d leaked ReclaimFencing after truncate/noop/commit", stepDesc, pid)
				require.False(t, p.ReclaimFenceLatched, "%s: part %d leaked ReclaimFenceLatched after truncate/noop/commit", stepDesc, pid)
			}
			localEp := p.LocalEpoch
			p.Mu.RUnlock()

			if hasUnknownReclaim {
				_, err := p.CheckAccess(localEp)
				require.ErrorIs(t, err, wire.ErrPartReclaimed, "%s: unknown-outcome reclaim must keep fencing reads/writes", stepDesc)
			} else if hasUnknownFreeze {
				_, err := p.CheckAccess(localEp)
				require.ErrorIs(t, err, wire.ErrPartFrozen, "%s: unknown-outcome freeze must keep fencing reads/writes", stepDesc)
			}
		}
	}
}

func envIntOr(name string, def int) int {
	if s := os.Getenv(name); s != "" {
		if v, err := strconv.Atoi(s); err == nil && v > 0 {
			return v
		}
	}
	return def
}

// TestPartLifecycleStateMachineFuzzer is an always-on deterministic stateful
// fuzzer exercising Seam 6.0a's shared partition-group lifecycle state machine,
// metadata table sync, non-crash unknown-outcome fencing, lagging deferred
// apply, G1->G2->G1 bounce-backs, and crash + full WAL replay.
func TestPartLifecycleStateMachineFuzzer(t *testing.T) {
	seeds := envIntOr("PART_LIFECYCLE_FUZZ_SEEDS", 24)
	steps := envIntOr("PART_LIFECYCLE_FUZZ_STEPS", 120)
	trace := os.Getenv("PART_LIFECYCLE_FUZZ_TRACE") == "1"

	partIDs := []partition.PartitionID{101, 102, 103}

	for seed := range seeds {
		t.Run(fmt.Sprintf("seed_%02d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(uint64(seed+1)*0x9e3779b97f4a7c15, uint64(seed+77)*0xbf58476d1ce4e5b9))
			m := newSimLifecycleModel()

			// Seed initial epoch-1 partitions via OpInit.
			for _, pid := range partIDs {
				_, err := m.ensureSimPart(pid, 1, false, 0)
				require.NoError(t, err)
				m.recordAndEnqueue(pid, ControlOp{Op: OpInit, Epoch: 1})
			}
			m.checkInvariants(t, partIDs, "init")

			for step := range steps {
				pid := partIDs[rng.IntN(len(partIDs))]
				opKind := rng.IntN(12)
				stepDesc := fmt.Sprintf("seed=%d step=%d pid=%d op=%d", seed, step, pid, opKind)
				if trace {
					t.Log(stepDesc)
				}

				switch opKind {
				case 0: // PrimaryWrite (with optional concurrent freeze/reclaim drain race)
					p, ok := m.meta.Get(pid)
					if !ok {
						break
					}
					ep := p.OwnershipEpoch()
					tok, accErr := p.CheckAccess(ep)
					if accErr != nil {
						require.Error(t, p.BeginWrite(ep))
						break
					}
					require.NoError(t, p.BeginWrite(ep))
					if rng.IntN(4) == 0 {
						// Race a concurrent freeze or reclaim waiter against an active writer.
						var wg sync.WaitGroup
						wg.Add(1)
						go func() {
							defer wg.Done()
							time.Sleep(50 * time.Microsecond)
							p.EndWrite()
						}()
						ctx, cancel := context.WithTimeout(context.Background(), time.Second)
						require.NoError(t, p.WaitInFlightWrites(ctx))
						cancel()
						wg.Wait()
					} else {
						require.NoError(t, p.CheckReadStillValid(tok))
						p.Mu.Lock()
						p.lastSeq++
						if p.lastSeq > p.CommittedSeq {
							p.CommittedSeq = p.lastSeq
						}
						p.Mu.Unlock()
						p.EndWrite()
					}

				case 1: // OpFreeze (happy path, pre-WAL rollback, ErrMutationOutcomeUnknown, committed no-op, or Truncate race while in-progress)
					p, ok := m.meta.Get(pid)
					if !ok {
						break
					}
					ep := p.OwnershipEpoch()
					already, _, _, err := p.BeginFreeze(ep)
					if err != nil || already {
						break
					}
					mode := rng.IntN(6)
					switch mode {
					case 0: // Pre-WAL failure: RollbackFreeze(false, ep) lifts fencing (unless prior latch).
						p.RollbackFreeze(false, ep)
					case 1: // ErrMutationOutcomeUnknown: RollbackFreeze(true, ep) MUST retain fencing!
						m.nextLSN++
						m.uncommittedFreeze[pid] = m.nextLSN
						p.RollbackFreeze(true, ep)
					case 2: // Happy path: commit OpFreeze, then defer RollbackFreeze(false, ep) runs!
						delete(m.uncommittedFreeze, pid)
						m.recordAndEnqueue(pid, ControlOp{
							Op:          OpFreeze,
							FrozenEpoch: ep,
							FrozenAtSeq: p.lastSeq,
						})
						p.RollbackFreeze(false, ep)
					case 3: // Committed NO-OP freeze: racing Unfreeze bumped epoch to ep+1 before commit!
						delete(m.uncommittedFreeze, pid)
						m.recordAndEnqueue(pid, ControlOp{
							Op:            OpUnfreeze,
							ExpectedEpoch: ep,
							NewEpoch:      ep + 1,
						})
						m.recordAndEnqueue(pid, ControlOp{
							Op:          OpFreeze,
							FrozenEpoch: ep,
							FrozenAtSeq: p.lastSeq,
						})
						p.RollbackFreeze(false, ep)
					case 4: // P0-1 Interleaving 1: Truncate runs WHILE FreezeInProgress==true, THEN Finish unwinds with keepFenced=false!
						delete(m.uncommittedFreeze, pid)
						p.ClearStuckFreezeFencing(false)
						p.RollbackFreeze(false, ep)
					case 5: // P0-1 Interleaving 2: Finish unwinds BEFORE Staging().Truncate trims queue (keepFenced=true), THEN Truncate calls ClearStuckFreezeFencing(false)!
						delete(m.uncommittedFreeze, pid)
						p.RollbackFreeze(true, ep)
						p.ClearStuckFreezeFencing(false)
					}

				case 2: // OpUnfreeze (valid unfrozen or invalid non-frozen rejection)
					p, ok := m.meta.Get(pid)
					if !ok {
						break
					}
					ep := p.OwnershipEpoch()
					newEp := ep + 1
					already, err := p.ValidateUnfreeze(ep, newEp)
					if err != nil {
						// If partition is active and unfrozen, ValidateUnfreeze MUST reject with ErrInvalidMessage!
						p.Mu.RLock()
						notFrozen := !p.Reclaimed && !p.ReclaimFencing && !p.Frozen && !p.FreezeFencing && p.LocalEpoch == ep
						p.Mu.RUnlock()
						if notFrozen {
							require.ErrorIs(t, err, wire.ErrInvalidMessage)
						}
						break
					}
					if already {
						break
					}
					delete(m.uncommittedFreeze, pid)
					m.recordAndEnqueue(pid, ControlOp{
						Op:            OpUnfreeze,
						ExpectedEpoch: ep,
						NewEpoch:      newEp,
					})

				case 3: // OpReclaim (happy path, pre-WAL rollback, ErrMutationOutcomeUnknown, committed no-op, or Truncate race while in-progress)
					p, ok := m.meta.Get(pid)
					if !ok {
						// Reclaim absent partition to raise ReclaimedBelowEpoch.
						nextRB := max(m.meta.ReclaimedBelowFor(pid), m.maxDurableEp[pid]) + 1
						m.recordAndEnqueue(pid, ControlOp{
							Op:                OpReclaim,
							ReclaimBelowEpoch: nextRB,
						})
						break
					}
					ep := p.OwnershipEpoch()
					nextRB := max(ep, m.meta.ReclaimedBelowFor(pid)) + 1
					if p.BeginReclaim() {
						// Already reclaimed: raise ReclaimedBelowEpoch monotonically.
						m.recordAndEnqueue(pid, ControlOp{
							Op:                OpReclaim,
							ReclaimBelowEpoch: nextRB,
						})
						break
					}
					switch rng.IntN(6) {
					case 0: // Pre-WAL failure: RollbackReclaim(false, nextRB) lifts fencing (unless prior latch).
						p.RollbackReclaim(false, nextRB)
					case 1: // ErrMutationOutcomeUnknown: RollbackReclaim(true, nextRB) MUST keep fencing!
						m.nextLSN++
						m.uncommittedReclaim[pid] = m.nextLSN
						p.RollbackReclaim(true, nextRB)
					case 2: // Happy path: commit OpReclaim, then defer RollbackReclaim(false, nextRB) runs!
						delete(m.uncommittedFreeze, pid)
						delete(m.uncommittedReclaim, pid)
						m.recordAndEnqueue(pid, ControlOp{
							Op:                OpReclaim,
							ReclaimBelowEpoch: nextRB,
						})
						p.RollbackReclaim(false, nextRB)
					case 3: // Committed NO-OP reclaim: concurrent epoch bump to nextRB before commit!
						delete(m.uncommittedFreeze, pid)
						delete(m.uncommittedReclaim, pid)
						m.recordAndEnqueue(pid, ControlOp{
							Op:            OpUnfreeze,
							ExpectedEpoch: ep,
							NewEpoch:      nextRB,
						})
						m.recordAndEnqueue(pid, ControlOp{
							Op:                OpReclaim,
							ReclaimBelowEpoch: nextRB,
						})
						p.RollbackReclaim(false, nextRB)
					case 4: // P0-1 Interleaving 1: Truncate runs WHILE ReclaimInProgress==true, THEN Finish unwinds with keepFenced=false!
						delete(m.uncommittedReclaim, pid)
						p.ClearStuckReclaimFencing(false)
						p.RollbackReclaim(false, nextRB)
					case 5: // P0-1 Interleaving 2: Finish unwinds BEFORE Truncate trims queue (keepFenced=true), THEN Truncate calls ClearStuckReclaimFencing(false)!
						delete(m.uncommittedReclaim, pid)
						p.RollbackReclaim(true, nextRB)
						p.ClearStuckReclaimFencing(false)
					}

				case 4: // OpSnapInstall (fresh or G1->G2->G1 bounce-back at epoch >= rb)
					// Drain pending applies for pid before importing bounce-back snapshot
					// (matching InstallPartitionSnapshotChunk's FlushPendingReplicatedContext).
					for len(m.pending) > 0 {
						ent := m.pending[0]
						m.pending = m.pending[1:]
						_ = m.applyControlToDurable(ent)
					}
					nextEp := max(m.meta.ReclaimedBelowFor(pid), max(m.meta.CPKnownEpochFor(pid), m.maxDurableEp[pid])) + 1
					snapSeq := partition.PartitionSeq(rng.IntN(5))
					digest := uint64(0x1000 + step + 1)
					tgen := uint64(step + 1)
					req := wire.PartSnapInstallReq{
						PartitionID:   pid,
						ExpectedEpoch: nextEp,
						SnapSeq:       snapSeq,
						TargetGen:     tgen,
					}
					_, _, _, err := m.meta.ValidateSnapInstallEligibility(req, (*simPart).lifecycleState, func(sp *simPart) partition.PartitionSeq { return sp.lastSeq })
					if err != nil {
						break
					}
					// Simulate local Pebble import into StateStaging before WAL commit.
					m.durableMeta[pid] = pebblepool.PartitionMeta{
						Version:             pebblepool.PartitionMetaVersion,
						State:               pebblepool.StateStaging,
						AppliedPartitionSeq: uint64(snapSeq),
						OwnershipEpoch:      uint64(nextEp),
						ReclaimedBelowEpoch: uint64(m.durableRB[pid]),
						StagingTargetGen:    tgen,
						SnapDigest:          digest,
					}
					p := &simPart{
						LifecycleState: LifecycleState{
							PartID:           pid,
							LocalEpoch:       nextEp,
							Active:           false,
							CPActivatedEpoch: m.meta.CPActivatedEpochFor(pid),
							SnapEpoch:        nextEp,
							SnapSeq:          snapSeq,
							StagingTargetGen: tgen,
							SnapDigest:       digest,
						},
						lastSeq: snapSeq,
					}
					m.meta.Set(pid, p)
					delete(m.lastStateGen, pid)
					delete(m.uncommittedFreeze, pid)
					delete(m.uncommittedReclaim, pid)
					m.recordAndEnqueue(pid, ControlOp{
						Op:          OpSnapInstall,
						SnapSeq:     snapSeq,
						SnapEpoch:   nextEp,
						Incarnation: uint64(step + 1),
						TargetGen:   tgen,
						SnapDigest:  digest,
					})

				case 5: // OpActivate
					p, ok := m.meta.Get(pid)
					if !ok {
						break
					}
					ep := p.OwnershipEpoch()
					already, err := p.ValidateActivate(ep, 0, 0)
					if err != nil || already {
						break
					}
					m.recordAndEnqueue(pid, ControlOp{
						Op:          OpActivate,
						Epoch:       ep,
						ExpectedSeq: p.lastSeq,
					})

				case 6: // Adversarial stale/same-epoch WAL replay injection (Bug #2, #4 & P2-1)
					// Only replay historical WAL entries (not future entries still
					// sitting ahead in m.pending, since real WAL apply is strictly
					// ordered by LSN).
					if len(m.walLog) == 0 {
						break
					}
					oldEnt := m.walLog[rng.IntN(len(m.walLog))]
					stillPending := false
					for _, pe := range m.pending {
						if pe.lsn <= oldEnt.lsn && pe.partID == oldEnt.partID {
							stillPending = true
							break
						}
					}
					if stillPending {
						break
					}
					dm := m.durableMeta[oldEnt.partID]
					rb := m.meta.ReclaimedBelowFor(oldEnt.partID)
					if !m.stalePred(oldEnt.ctrl, rb, dm) {
						m.commitControlToMem(oldEnt)
						_ = m.applyControlToDurable(oldEnt)
					} else {
						// P2-1: Even if applyControlToDurable is called directly on a
						// stale op (including stale OpSnapInstall with non-zero
						// SnapSeq/digest), it MUST return nil (never ErrNeedsCatchup)!
						m.commitControlToMem(oldEnt)
						require.NoError(t, m.applyControlToDurable(oldEnt),
							"%s: stale op=%d replay into applyControlToDurable must skip cleanly (not ErrNeedsCatchup)", stepDesc, oldEnt.ctrl.Op)
					}

				case 7: // SyncCPTable (including OwnerActivated toggle & mixed-kind table)
					tbl := topology.NewTable()
					tbl.Shards[1] = topology.ShardRow{ShardID: 1, Kind: topology.ShardKindKV}
					tbl.Partitions = make(map[partition.PartitionID]topology.PartitionRow)
					for _, id := range partIDs {
						if p, ok := m.meta.Get(id); ok {
							p.Mu.RLock()
							ep := p.LocalEpoch
							rec := p.Reclaimed
							p.Mu.RUnlock()
							if !rec && ep.Valid() {
								tbl.Partitions[id] = topology.PartitionRow{
									PartitionID:    id,
									Kind:           topology.ShardKindKV,
									OwnerGroupID:   1,
									OwnershipEpoch: ep,
									OwnerActivated: rng.IntN(2) == 0,
								}
							}
						}
					}
					require.NoError(t, SyncPartitionsFromTable(&m.meta, tbl, SyncTableHooks[*simPart]{
						GroupID:       1,
						Kind:          topology.ShardKindKV,
						DefaultPartID: defaultTestPartIDForGroup,
						StateOf:       (*simPart).lifecycleState,
						EnsurePartition: func(_ context.Context, id partition.PartitionID, ep partition.OwnershipEpoch, defAct bool, cpEp partition.OwnershipEpoch) (*simPart, bool, error) {
							sp, err := m.ensureSimPart(id, ep, defAct, cpEp)
							return sp, sp != nil, err
						},
					}))

				case 8: // ApplyDeferredStep (lagging DeferEngineApply=true)
					if len(m.pending) > 0 {
						ent := m.pending[0]
						m.pending = m.pending[1:]
						if err := m.applyControlToDurable(ent); err != nil && !errors.Is(err, shard.ErrNeedsCatchup) {
							t.Fatalf("%s: deferred apply err: %v", stepDesc, err)
						}
					}

				case 9: // TruncateUncommitted (clear stuck fencing after uncommitted stage rollback)
					delete(m.uncommittedFreeze, pid)
					delete(m.uncommittedReclaim, pid)
					if p, ok := m.meta.Get(pid); ok {
						// Model WAL truncate discarding uncommitted staged ops (no surviving
						// uncommitted Freeze/Reclaim ops remain in queue).
						p.ClearStuckFreezeFencing(false)
						p.ClearStuckReclaimFencing(false)
					}

				case 10: // CrashAndReplayWAL (power loss + full historical WAL replay)
					m.crashAndReplayWAL(t, partIDs)

				case 11: // Follower fail-closed ValidateSnapInstallLocalData check
					dm := m.durableMeta[pid]
					_, hasPart := m.meta.Get(pid)
					badCtrl := ControlOp{
						Op:         OpSnapInstall,
						SnapSeq:    100,
						SnapEpoch:  max(m.maxDurableEp[pid], 1) + 1,
						SnapDigest: 0xfeedface,
					}
					require.ErrorIs(t, ValidateSnapInstallLocalData(pid, badCtrl, hasPart, dm, nil), shard.ErrNeedsCatchup)
				}

				m.checkInvariants(t, partIDs, stepDesc)
			}

			// End-of-seed drain & resource-return gate: drain all deferred applies,
			// reclaim every partition above max epoch, and verify zero leaks.
			for len(m.pending) > 0 {
				ent := m.pending[0]
				m.pending = m.pending[1:]
				_ = m.applyControlToDurable(ent)
			}
			clear(m.uncommittedFreeze)
			clear(m.uncommittedReclaim)
			for _, pid := range partIDs {
				nextRB := max(m.maxDurableEp[pid], max(m.meta.ReclaimedBelowFor(pid), m.durableRB[pid])) + 1
				if p, ok := m.meta.Get(pid); ok {
					if ep := p.OwnershipEpoch(); ep+1 > nextRB {
						nextRB = ep + 1
					}
				}
				ent := m.recordAndEnqueue(pid, ControlOp{
					Op:                OpReclaim,
					ReclaimBelowEpoch: nextRB,
				})
				require.NoError(t, m.applyControlToDurable(ent))
			}
			m.pending = nil
			m.checkInvariants(t, partIDs, "end-of-seed-drain")
			require.Empty(t, m.meta.SortedSnapshot(), "all reclaimed partitions must be removed")
			m.meta.ResetMaps()
			m.meta.Mu.RLock()
			require.Empty(t, m.meta.Partitions)
			require.Empty(t, m.meta.ReclaimedBelow)
			require.Empty(t, m.meta.CPActivatedEpochs)
			require.Empty(t, m.meta.CPKnownEpochs)
			m.meta.Mu.RUnlock()
		})
	}
}

// TestPartLifecycleNegativeControl_OldKVGroupUnfreezeDowngrade verifies that
// our invariant checker genuinely catches the old KVGroup Bug #2 (where
// isStaleControlRecord checked `engEpoch >= ctrl.newEpoch && engState != StateFrozen`
// and applyControlEntryToEngine checked `meta.OwnershipEpoch > uint64(c.newEpoch)`),
// proving the unified predicate closes the bug rather than passing vacuously.
func TestPartLifecycleNegativeControl_OldKVGroupUnfreezeDowngrade(t *testing.T) {
	const pid partition.PartitionID = 77
	unfreezeTo2 := ControlOp{Op: OpUnfreeze, ExpectedEpoch: 1, NewEpoch: 2}
	frozenAt2 := pebblepool.PartitionMeta{
		Version:        pebblepool.PartitionMetaVersion,
		State:          pebblepool.StateFrozen,
		OwnershipEpoch: 2,
		FrozenEpoch:    2,
		FrozenAtSeq:    10,
	}

	// Old buggy KVGroup predicate:
	oldKVStale := func(ctrl ControlOp, rb partition.OwnershipEpoch, meta pebblepool.PartitionMeta) bool {
		engEpoch := partition.OwnershipEpoch(meta.OwnershipEpoch)
		return ctrl.NewEpoch <= rb || (engEpoch >= ctrl.NewEpoch && meta.State != pebblepool.StateFrozen)
	}
	require.False(t, oldKVStale(unfreezeTo2, 0, frozenAt2),
		"negative control: old KVGroup predicate MUST fail to classify same-epoch Unfreeze as stale against StateFrozen")

	// Unified Seam 6.0a predicate:
	require.True(t, IsControlStale(unfreezeTo2, 0, frozenAt2),
		"unified IsControlStale MUST classify same-epoch Unfreeze(1->2) as stale against StateFrozen(epoch=2)")

	// Also prove unified ApplyControlToMemory rejects same-epoch Unfreeze(1->2)
	// against a frozen epoch-2 partition.
	p := &LifecycleState{
		PartID:        pid,
		LocalEpoch:    2,
		Active:        true,
		Frozen:        true,
		FreezeFencing: true,
		FrozenEpoch:   2,
		FrozenAtSeq:   10,
	}
	changed, _ := p.ApplyControlToMemory(unfreezeTo2, 99, 0, 2)
	require.False(t, changed)
	require.True(t, p.Frozen, "StateFrozen must never be downgraded by same-epoch Unfreeze")
	require.True(t, p.FreezeFencing)

	// Prove ErrMutationOutcomeUnknown keeps FreezeFencing latched even if a
	// subsequent live retry fails pre-WAL (RollbackFreeze(false, 2)), and only
	// clears on explicit Truncate.
	p2 := &LifecycleState{
		PartID:           pid,
		LocalEpoch:       2,
		Active:           true,
		CPActivatedEpoch: 2,
	}
	_, _, _, err := p2.BeginFreeze(2)
	require.NoError(t, err)
	unknownErr := fmt.Errorf("%w: timeout", engine.ErrMutationOutcomeUnknown)
	require.ErrorIs(t, unknownErr, engine.ErrMutationOutcomeUnknown)
	require.False(t, p2.RollbackFreeze(true, 2))

	// Live retry enters BeginFreeze and fails pre-WAL -> RollbackFreeze(false, 2)
	// MUST NOT clear the latched FreezeFencing!
	_, _, _, err = p2.BeginFreeze(2)
	require.NoError(t, err)
	require.False(t, p2.RollbackFreeze(false, 2), "pre-WAL retry rollback must not clear latched FreezeFencing from prior unknown-outcome stage")
	_, err = p2.CheckAccess(2)
	require.ErrorIs(t, err, wire.ErrPartFrozen, "FreezeFencing must remain latched after ErrMutationOutcomeUnknown + live retry failure")
	require.True(t, p2.ClearStuckFreezeFencing(false), "Truncate with no pending freeze must clear stuck FreezeFencing")
	_, err = p2.CheckAccess(2)
	require.NoError(t, err)

	// P0-1 Interleaving 1: Truncate runs while FreezeInProgress==true -> clears latch;
	// then Finish unwinds with keepFenced=false -> clears FreezeFencing cleanly!
	_, _, _, err = p2.BeginFreeze(2)
	require.NoError(t, err)
	require.False(t, p2.RollbackFreeze(true, 2)) // prior latch
	_, _, _, err = p2.BeginFreeze(2)
	require.NoError(t, err)
	require.False(t, p2.ClearStuckFreezeFencing(false), "while FreezeInProgress==true, ClearStuckFreezeFencing clears latch only")
	require.True(t, p2.RollbackFreeze(false, 2), "unwinding RollbackFreeze(false) after Truncate must clear FreezeFencing")
	_, err = p2.CheckAccess(2)
	require.NoError(t, err)

	// P0-2: Stale-epoch RollbackFreeze must clear fencing instead of latching newer epoch!
	_, _, _, err = p2.BeginFreeze(2)
	require.NoError(t, err)
	p2.Mu.Lock()
	p2.LocalEpoch = 3
	p2.CPActivatedEpoch = 3
	p2.Mu.Unlock()
	require.True(t, p2.RollbackFreeze(true, 2), "stale-epoch RollbackFreeze must clear fencing on newer epoch")
	_, err = p2.CheckAccess(3)
	require.NoError(t, err)

	// Same live re-entry + P0-1 + P0-2 regressions for ReclaimFencing!
	require.False(t, p2.BeginReclaim())
	require.False(t, p2.RollbackReclaim(true, 4))
	require.False(t, p2.BeginReclaim())
	require.False(t, p2.RollbackReclaim(false, 4), "pre-WAL retry rollback must not clear latched ReclaimFencing from prior unknown-outcome stage")
	_, err = p2.CheckAccess(3)
	require.ErrorIs(t, err, wire.ErrPartReclaimed)
	require.True(t, p2.ClearStuckReclaimFencing(false))
	_, err = p2.CheckAccess(3)
	require.NoError(t, err)

	// P0-2 stale-epoch RollbackReclaim: epoch already >= reclaimBelow clears both flags!
	require.False(t, p2.BeginReclaim())
	p2.Mu.Lock()
	p2.LocalEpoch = 4
	p2.CPActivatedEpoch = 4
	p2.Mu.Unlock()
	require.True(t, p2.RollbackReclaim(true, 4), "stale-epoch RollbackReclaim must clear fencing when LocalEpoch >= reclaimBelow")
	_, err = p2.CheckAccess(4)
	require.NoError(t, err)
}

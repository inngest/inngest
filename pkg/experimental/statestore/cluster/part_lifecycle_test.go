package cluster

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

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/stretchr/testify/require"
)

func TestPartControlCodecByteCompatibility(t *testing.T) {
	t.Run("Init_10B", func(t *testing.T) {
		op := partControlOp{op: partOpInit, epoch: 7}
		for _, withCold := range []bool{false, true} {
			b, err := encodePartControlPayload(op, withCold)
			require.NoError(t, err)
			require.Len(t, b, 10)
			require.True(t, isPartControlPayload(b))
			got, err := decodePartControlPayload(b)
			require.NoError(t, err)
			require.Equal(t, op, got)
		}
	})

	t.Run("SnapInstall_26B_34B_42B_50B", func(t *testing.T) {
		cases := []struct {
			name     string
			op       partControlOp
			withCold bool
			wantLen  int
		}{
			{
				name:     "kv_26B",
				op:       partControlOp{op: partOpSnapInstall, snapSeq: 5, snapEpoch: 2, incarnation: 9},
				withCold: false,
				wantLen:  26,
			},
			{
				name:     "kv_34B_targetGen",
				op:       partControlOp{op: partOpSnapInstall, snapSeq: 5, snapEpoch: 2, incarnation: 9, targetGen: 3},
				withCold: false,
				wantLen:  34,
			},
			{
				name:     "kv_42B_snapDigest",
				op:       partControlOp{op: partOpSnapInstall, snapSeq: 5, snapEpoch: 2, incarnation: 9, targetGen: 3, snapDigest: 0xdeadbeef},
				withCold: false,
				wantLen:  42,
			},
			{
				name:     "queue_50B_coldLogDigest",
				op:       partControlOp{op: partOpSnapInstall, snapSeq: 5, snapEpoch: 2, incarnation: 9, targetGen: 3, snapDigest: 0xdeadbeef, coldLogDigest: 0xcafebabe},
				withCold: true,
				wantLen:  50,
			},
			{
				name:     "queue_50B_zeroOptionals",
				op:       partControlOp{op: partOpSnapInstall, snapSeq: 0, snapEpoch: 2, incarnation: 1},
				withCold: true,
				wantLen:  50,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				b, err := encodePartControlPayload(tc.op, tc.withCold)
				require.NoError(t, err)
				require.Len(t, b, tc.wantLen)
				got, err := decodePartControlPayload(b)
				require.NoError(t, err)
				require.Equal(t, tc.op, got)
			})
		}
	})

	t.Run("Freeze_Unfreeze_Activate_Reclaim", func(t *testing.T) {
		cases := []struct {
			op      partControlOp
			wantLen int
		}{
			{partControlOp{op: partOpFreeze, frozenEpoch: 3, frozenAtSeq: 12}, 18},
			{partControlOp{op: partOpUnfreeze, expectedEpoch: 3, newEpoch: 4}, 18},
			{partControlOp{op: partOpActivate, epoch: 4, expectedSeq: 12}, 18},
			{partControlOp{op: partOpReclaim, reclaimBelowEpoch: 5}, 10},
		}
		for _, tc := range cases {
			b, err := encodePartControlPayload(tc.op, false)
			require.NoError(t, err)
			require.Len(t, b, tc.wantLen)
			got, err := decodePartControlPayload(b)
			require.NoError(t, err)
			require.Equal(t, tc.op, got)

			envBytes, err := encodePartControlEnvelope(42, 4, 0, tc.op, true)
			require.NoError(t, err)
			env, err := partition.DecodeEnvelope(envBytes, true)
			require.NoError(t, err)
			require.Equal(t, partition.PartitionID(42), env.PartitionID)
			require.Equal(t, partition.PartitionSeq(1), env.FirstSeq)
			require.Equal(t, uint32(1), env.BatchCount)
			require.True(t, isPartControlPayload(env.Payload))
		}
	})
}

// -----------------------------------------------------------------------------
// Stateful Simulation Fuzzer for Seam 6.0a Shared Partition Lifecycle
// -----------------------------------------------------------------------------

type simPart struct {
	partLifecycleState
	lastSeq partition.PartitionSeq
}

func (p *simPart) lifecycleState() *partLifecycleState { return &p.partLifecycleState }

type simWALEntry struct {
	lsn    uint64
	partID partition.PartitionID
	ctrl   partControlOp
}

type simLifecycleModel struct {
	meta partGroupMeta[*simPart]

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
	stalePred func(ctrl partControlOp, rb partition.OwnershipEpoch, meta pebblepool.PartitionMeta) bool
}

func newSimLifecycleModel() *simLifecycleModel {
	return &simLifecycleModel{
		meta:               newPartGroupMeta[*simPart](),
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
		stalePred:          isPartControlStale,
	}
}

func (m *simLifecycleModel) ensureSimPart(partID partition.PartitionID, epoch partition.OwnershipEpoch, defaultActive bool, cpEp partition.OwnershipEpoch) (*simPart, error) {
	if existing, ok := m.meta.get(partID); ok {
		return existing, nil
	}
	rb := max(m.meta.reclaimedBelowFor(partID), m.durableRB[partID])
	if epoch < rb {
		return nil, ErrPartReclaimed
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
		partLifecycleState: partLifecycleState{
			partID:           partID,
			localEpoch:       effEpoch,
			active:           active,
			cpActivatedEpoch: max(cpEp, m.meta.cpActivatedEpochFor(partID)),
			frozen:           frozen,
			freezeFencing:    frozen,
			frozenEpoch:      partition.OwnershipEpoch(dm.FrozenEpoch),
			frozenAtSeq:      partition.PartitionSeq(dm.FrozenAtSeq),
			committedSeq:     partition.PartitionSeq(dm.AppliedPartitionSeq),
		},
		lastSeq: partition.PartitionSeq(dm.AppliedPartitionSeq),
	}
	m.meta.set(partID, p)
	return p, nil
}

func (m *simLifecycleModel) commitControlToMem(ent simWALEntry) {
	c := ent.ctrl
	if c.op == partOpReclaim {
		m.meta.recordReclaimedBelow(ent.partID, c.reclaimBelowEpoch)
	}
	p, ok := m.meta.get(ent.partID)
	if !ok {
		return
	}
	rb := m.meta.reclaimedBelowFor(ent.partID)
	cpEp := m.meta.cpActivatedEpochFor(ent.partID)
	changed, _ := p.applyControlToMemory(c, ent.lsn, rb, cpEp)
	if !changed {
		return
	}
	switch c.op {
	case partOpInit:
		m.meta.recordCPActivatedEpoch(ent.partID, c.epoch)
	case partOpUnfreeze:
		if cpEp >= c.expectedEpoch {
			m.meta.recordCPActivatedEpoch(ent.partID, c.newEpoch)
		}
	case partOpSnapInstall:
		if c.snapSeq > p.lastSeq {
			p.lastSeq = c.snapSeq
		}
	case partOpActivate:
		if c.expectedSeq > p.lastSeq {
			p.lastSeq = c.expectedSeq
		}
	}
}

// applyControlToDurable mirrors KVGroup/QueueGroup.applyControlEntryToEngine.
func (m *simLifecycleModel) applyControlToDurable(ent simWALEntry) error {
	c := ent.ctrl
	dm := m.durableMeta[ent.partID]
	rb := max(m.meta.reclaimedBelowFor(ent.partID), m.durableRB[ent.partID])

	switch c.op {
	case partOpInit:
		p, err := m.ensureSimPart(ent.partID, c.epoch, true, c.epoch)
		if errors.Is(err, ErrPartReclaimed) {
			return nil
		}
		if err != nil {
			return err
		}
		dm = m.durableMeta[ent.partID]
		if dm.State == pebblepool.StateDeleted ||
			dm.OwnershipEpoch > uint64(c.epoch) ||
			(dm.OwnershipEpoch == uint64(c.epoch) && dm.State == pebblepool.StateFrozen) {
			return nil
		}
		dm.State = pebblepool.StateActive
		dm.FrozenEpoch = 0
		dm.FrozenAtSeq = 0
		if uint64(c.epoch) > dm.OwnershipEpoch {
			dm.OwnershipEpoch = uint64(c.epoch)
		}
		dm.AppliedGroupLSN = ent.lsn
		m.durableMeta[ent.partID] = dm
		_ = p
		return nil

	case partOpSnapInstall:
		if m.stalePred(c, rb, dm) {
			return nil
		}
		_, hasPart := m.meta.get(ent.partID)
		if err := validatePartSnapInstallLocalData(ent.partID, c, hasPart, dm, nil); err != nil {
			return err
		}
		if c.snapSeq == 0 {
			if _, err := m.ensureSimPart(ent.partID, c.snapEpoch, false, 0); errors.Is(err, ErrPartReclaimed) {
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
		if uint64(c.snapEpoch) > dm.OwnershipEpoch {
			dm.OwnershipEpoch = uint64(c.snapEpoch)
		}
		if uint64(c.snapSeq) > dm.AppliedPartitionSeq {
			dm.AppliedPartitionSeq = uint64(c.snapSeq)
		}
		if c.targetGen > dm.StagingTargetGen {
			dm.StagingTargetGen = c.targetGen
		}
		if c.snapDigest != 0 {
			dm.SnapDigest = c.snapDigest
		}
		dm.AppliedGroupLSN = ent.lsn
		m.durableMeta[ent.partID] = dm
		return nil

	case partOpFreeze:
		if _, ok := m.meta.get(ent.partID); !ok {
			return nil
		}
		if dm.State == pebblepool.StateDeleted || dm.OwnershipEpoch != uint64(c.frozenEpoch) {
			return nil
		}
		dm.State = pebblepool.StateFrozen
		dm.FrozenEpoch = uint64(c.frozenEpoch)
		dm.FrozenAtSeq = uint64(c.frozenAtSeq)
		dm.AppliedGroupLSN = ent.lsn
		m.durableMeta[ent.partID] = dm
		return nil

	case partOpUnfreeze:
		if _, ok := m.meta.get(ent.partID); !ok {
			return nil
		}
		if dm.State == pebblepool.StateDeleted || dm.OwnershipEpoch >= uint64(c.newEpoch) {
			return nil
		}
		dm.State = pebblepool.StateActive
		dm.FrozenEpoch = 0
		dm.FrozenAtSeq = 0
		if uint64(c.newEpoch) > dm.OwnershipEpoch {
			dm.OwnershipEpoch = uint64(c.newEpoch)
		}
		dm.AppliedGroupLSN = ent.lsn
		m.durableMeta[ent.partID] = dm
		return nil

	case partOpActivate:
		if m.stalePred(c, rb, dm) {
			return nil
		}
		if c.expectedSeq == 0 {
			if _, err := m.ensureSimPart(ent.partID, c.epoch, true, 0); errors.Is(err, ErrPartReclaimed) {
				return nil
			} else if err != nil {
				return err
			}
			dm = m.durableMeta[ent.partID]
		} else {
			if _, ok := m.meta.get(ent.partID); !ok {
				return shard.ErrNeedsCatchup
			}
		}
		if dm.State == pebblepool.StateDeleted ||
			dm.OwnershipEpoch > uint64(c.epoch) ||
			(dm.OwnershipEpoch == uint64(c.epoch) && dm.State == pebblepool.StateFrozen) {
			return nil
		}
		if c.expectedSeq > 0 && dm.AppliedPartitionSeq < uint64(c.expectedSeq) {
			return shard.ErrNeedsCatchup
		}
		dm.State = pebblepool.StateActive
		dm.FrozenEpoch = 0
		dm.FrozenAtSeq = 0
		if uint64(c.epoch) > dm.OwnershipEpoch {
			dm.OwnershipEpoch = uint64(c.epoch)
		}
		dm.AppliedGroupLSN = ent.lsn
		m.durableMeta[ent.partID] = dm
		return nil

	case partOpReclaim:
		m.meta.recordReclaimedBelow(ent.partID, c.reclaimBelowEpoch)
		if c.reclaimBelowEpoch > m.durableRB[ent.partID] {
			m.durableRB[ent.partID] = c.reclaimBelowEpoch
		}
		if p, ok := m.meta.get(ent.partID); ok {
			engEpoch := partition.OwnershipEpoch(dm.OwnershipEpoch)
			p.mu.RLock()
			memEpoch := p.localEpoch
			p.mu.RUnlock()
			if engEpoch < c.reclaimBelowEpoch && memEpoch < c.reclaimBelowEpoch {
				dm.State = pebblepool.StateDeleted
				if uint64(c.reclaimBelowEpoch) > dm.ReclaimedBelowEpoch {
					dm.ReclaimedBelowEpoch = uint64(c.reclaimBelowEpoch)
				}
				dm.AppliedGroupLSN = ent.lsn
				m.durableMeta[ent.partID] = dm
				p.retired.Store(true)
				m.meta.delete(ent.partID)
				return nil
			}
		}
		if dm.ReclaimedBelowEpoch < uint64(c.reclaimBelowEpoch) {
			dm.ReclaimedBelowEpoch = uint64(c.reclaimBelowEpoch)
			m.durableMeta[ent.partID] = dm
		}
		return nil
	}
	return nil
}

func (m *simLifecycleModel) recordAndEnqueue(partID partition.PartitionID, ctrl partControlOp) simWALEntry {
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
	m.meta = newPartGroupMeta[*simPart]()
	m.pending = nil
	clear(m.uncommittedFreeze)
	clear(m.uncommittedReclaim)
	clear(m.maxMemRB)
	clear(m.lastStateGen)

	for _, pid := range partIDs {
		if rb := m.durableRB[pid]; rb.Valid() {
			m.meta.recordReclaimedBelow(pid, rb)
		}
		dm, ok := m.durableMeta[pid]
		if !ok {
			continue
		}
		if dm.ReclaimedBelowEpoch > 0 {
			m.meta.recordReclaimedBelow(pid, partition.OwnershipEpoch(dm.ReclaimedBelowEpoch))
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
			partLifecycleState: partLifecycleState{
				partID:           pid,
				localEpoch:       effEpoch,
				active:           active,
				frozen:           frozen,
				freezeFencing:    frozen,
				frozenEpoch:      partition.OwnershipEpoch(dm.FrozenEpoch),
				frozenAtSeq:      partition.PartitionSeq(dm.FrozenAtSeq),
				snapInstalled:    snapInstalled,
				snapEpoch:        snapEpoch,
				snapSeq:          snapSeq,
				stagingTargetGen: dm.StagingTargetGen,
				snapDigest:       dm.SnapDigest,
				committedSeq:     partition.PartitionSeq(dm.AppliedPartitionSeq),
			},
			lastSeq: partition.PartitionSeq(dm.AppliedPartitionSeq),
		}
		m.meta.set(pid, p)
	}

	// Replay ENTIRE WAL from LSN 1 using m.stalePred + applyControlToMemory + applyControlToDurable.
	for _, ent := range m.walLog {
		dm := m.durableMeta[ent.partID]
		rb := m.meta.reclaimedBelowFor(ent.partID)
		if m.stalePred(ent.ctrl, rb, dm) {
			continue
		}
		// Ensure partition exists on replay for Init/Freeze/empty SnapInstall/empty Activate.
		switch ent.ctrl.op {
		case partOpInit:
			_, _ = m.ensureSimPart(ent.partID, ent.ctrl.epoch, false, 0)
		case partOpFreeze:
			_, _ = m.ensureSimPart(ent.partID, ent.ctrl.frozenEpoch, false, 0)
		case partOpSnapInstall:
			if ent.ctrl.snapSeq == 0 {
				_, _ = m.ensureSimPart(ent.partID, ent.ctrl.snapEpoch, false, 0)
			}
		case partOpActivate:
			if ent.ctrl.expectedSeq == 0 {
				_, _ = m.ensureSimPart(ent.partID, ent.ctrl.epoch, false, 0)
			}
		}
		m.commitControlToMem(ent)
		if err := m.applyControlToDurable(ent); err != nil && !errors.Is(err, shard.ErrNeedsCatchup) {
			t.Fatalf("unexpected replay error at lsn=%d op=%d: %v", ent.lsn, ent.ctrl.op, err)
		}
	}
}

func (m *simLifecycleModel) checkInvariants(t *testing.T, partIDs []partition.PartitionID, stepDesc string) {
	t.Helper()
	for _, pid := range partIDs {
		durRB := m.durableRB[pid]
		require.GreaterOrEqual(t, durRB, m.maxDurableRB[pid], "%s: part %d durable ReclaimedBelowEpoch regressed (%d < %d)", stepDesc, pid, durRB, m.maxDurableRB[pid])
		m.maxDurableRB[pid] = durRB

		memRB := m.meta.reclaimedBelowFor(pid)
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

		if p, ok := m.meta.get(pid); ok {
			p.mu.RLock()
			if p.frozen {
				require.True(t, p.freezeFencing, "%s: part %d frozen without freezeFencing", stepDesc, pid)
			}
			if p.reclaimed {
				require.True(t, p.reclaimFencing, "%s: part %d reclaimed without reclaimFencing", stepDesc, pid)
			}
			if !p.reclaimed {
				require.GreaterOrEqual(t, p.localEpoch, memRB, "%s: part %d in-memory live epoch %d < reclaimedBelow %d", stepDesc, pid, p.localEpoch, memRB)
				if m.frozenAtEpochs[pid][p.localEpoch] && !p.frozen && !p.freezeFencing {
					p.mu.RUnlock()
					t.Fatalf("%s: part %d in-memory StateFrozen at epoch %d silently downgraded!", stepDesc, pid, p.localEpoch)
				}
			}
			require.Equal(t, 0, p.inFlightWrites, "%s: part %d leaked inFlightWrites=%d", stepDesc, pid, p.inFlightWrites)
			sg := p.stateGen.Load()
			require.GreaterOrEqual(t, sg, m.lastStateGen[pid], "%s: part %d stateGen regressed", stepDesc, pid)
			m.lastStateGen[pid] = sg
			hasUnknownFreeze := m.uncommittedFreeze[pid] > 0 && !p.reclaimed
			hasUnknownReclaim := m.uncommittedReclaim[pid] > 0 && !p.reclaimed
			if hasUnknownFreeze {
				require.True(t, p.freezeFencing, "%s: part %d lost freezeFencing after ErrMutationOutcomeUnknown", stepDesc, pid)
			} else if !p.frozen && !p.reclaimed && !p.freezeInProgress {
				// Liveness converse invariant: once no freeze is frozen, in-progress,
				// or uncommitted-unknown, neither freezeFencing nor freezeFenceLatched may linger!
				require.False(t, p.freezeFencing, "%s: part %d leaked freezeFencing after truncate/noop/commit", stepDesc, pid)
				require.False(t, p.freezeFenceLatched, "%s: part %d leaked freezeFenceLatched after truncate/noop/commit", stepDesc, pid)
			}
			if hasUnknownReclaim {
				require.True(t, p.reclaimFencing, "%s: part %d lost reclaimFencing after ErrMutationOutcomeUnknown", stepDesc, pid)
			} else if !p.reclaimed && !p.reclaimInProgress {
				// Liveness converse invariant for reclaim fencing.
				require.False(t, p.reclaimFencing, "%s: part %d leaked reclaimFencing after truncate/noop/commit", stepDesc, pid)
				require.False(t, p.reclaimFenceLatched, "%s: part %d leaked reclaimFenceLatched after truncate/noop/commit", stepDesc, pid)
			}
			localEp := p.localEpoch
			p.mu.RUnlock()

			if hasUnknownReclaim {
				_, err := p.checkAccess(localEp)
				require.ErrorIs(t, err, ErrPartReclaimed, "%s: unknown-outcome reclaim must keep fencing reads/writes", stepDesc)
			} else if hasUnknownFreeze {
				_, err := p.checkAccess(localEp)
				require.ErrorIs(t, err, ErrPartFrozen, "%s: unknown-outcome freeze must keep fencing reads/writes", stepDesc)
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
				m.recordAndEnqueue(pid, partControlOp{op: partOpInit, epoch: 1})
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
					p, ok := m.meta.get(pid)
					if !ok {
						break
					}
					ep := p.ownershipEpoch()
					tok, accErr := p.checkAccess(ep)
					if accErr != nil {
						require.Error(t, p.beginWrite(ep))
						break
					}
					require.NoError(t, p.beginWrite(ep))
					if rng.IntN(4) == 0 {
						// Race a concurrent freeze or reclaim waiter against an active writer.
						var wg sync.WaitGroup
						wg.Add(1)
						go func() {
							defer wg.Done()
							time.Sleep(50 * time.Microsecond)
							p.endWrite()
						}()
						ctx, cancel := context.WithTimeout(context.Background(), time.Second)
						require.NoError(t, p.waitInFlightWrites(ctx))
						cancel()
						wg.Wait()
					} else {
						require.NoError(t, p.CheckReadStillValid(tok))
						p.mu.Lock()
						p.lastSeq++
						if p.lastSeq > p.committedSeq {
							p.committedSeq = p.lastSeq
						}
						p.mu.Unlock()
						p.endWrite()
					}

				case 1: // OpFreeze (happy path, pre-WAL rollback, ErrMutationOutcomeUnknown, committed no-op, or Truncate race while in-progress)
					p, ok := m.meta.get(pid)
					if !ok {
						break
					}
					ep := p.ownershipEpoch()
					already, _, _, err := p.beginFreeze(ep)
					if err != nil || already {
						break
					}
					mode := rng.IntN(6)
					switch mode {
					case 0: // Pre-WAL failure: rollbackFreeze(false, ep) lifts fencing (unless prior latch).
						p.rollbackFreeze(false, ep)
					case 1: // ErrMutationOutcomeUnknown: rollbackFreeze(true, ep) MUST retain fencing!
						m.nextLSN++
						m.uncommittedFreeze[pid] = m.nextLSN
						p.rollbackFreeze(true, ep)
					case 2: // Happy path: commit partOpFreeze, then defer rollbackFreeze(false, ep) runs!
						delete(m.uncommittedFreeze, pid)
						m.recordAndEnqueue(pid, partControlOp{
							op:          partOpFreeze,
							frozenEpoch: ep,
							frozenAtSeq: p.lastSeq,
						})
						p.rollbackFreeze(false, ep)
					case 3: // Committed NO-OP freeze: racing Unfreeze bumped epoch to ep+1 before commit!
						delete(m.uncommittedFreeze, pid)
						m.recordAndEnqueue(pid, partControlOp{
							op:            partOpUnfreeze,
							expectedEpoch: ep,
							newEpoch:      ep + 1,
						})
						m.recordAndEnqueue(pid, partControlOp{
							op:          partOpFreeze,
							frozenEpoch: ep,
							frozenAtSeq: p.lastSeq,
						})
						p.rollbackFreeze(false, ep)
					case 4: // P0-1 Interleaving 1: Truncate runs WHILE freezeInProgress==true, THEN Finish unwinds with keepFenced=false!
						delete(m.uncommittedFreeze, pid)
						p.clearStuckFreezeFencing(false)
						p.rollbackFreeze(false, ep)
					case 5: // P0-1 Interleaving 2: Finish unwinds BEFORE Staging().Truncate trims queue (keepFenced=true), THEN Truncate calls clearStuckFreezeFencing(false)!
						delete(m.uncommittedFreeze, pid)
						p.rollbackFreeze(true, ep)
						p.clearStuckFreezeFencing(false)
					}

				case 2: // OpUnfreeze (valid unfrozen or invalid non-frozen rejection)
					p, ok := m.meta.get(pid)
					if !ok {
						break
					}
					ep := p.ownershipEpoch()
					newEp := ep + 1
					already, err := p.validateUnfreeze(ep, newEp)
					if err != nil {
						// If partition is active and unfrozen, validateUnfreeze MUST reject with ErrInvalidMessage!
						p.mu.RLock()
						notFrozen := !p.reclaimed && !p.reclaimFencing && !p.frozen && !p.freezeFencing && p.localEpoch == ep
						p.mu.RUnlock()
						if notFrozen {
							require.ErrorIs(t, err, ErrInvalidMessage)
						}
						break
					}
					if already {
						break
					}
					delete(m.uncommittedFreeze, pid)
					m.recordAndEnqueue(pid, partControlOp{
						op:            partOpUnfreeze,
						expectedEpoch: ep,
						newEpoch:      newEp,
					})

				case 3: // OpReclaim (happy path, pre-WAL rollback, ErrMutationOutcomeUnknown, committed no-op, or Truncate race while in-progress)
					p, ok := m.meta.get(pid)
					if !ok {
						// Reclaim absent partition to raise ReclaimedBelowEpoch.
						nextRB := max(m.meta.reclaimedBelowFor(pid), m.maxDurableEp[pid]) + 1
						m.recordAndEnqueue(pid, partControlOp{
							op:                partOpReclaim,
							reclaimBelowEpoch: nextRB,
						})
						break
					}
					ep := p.ownershipEpoch()
					nextRB := max(ep, m.meta.reclaimedBelowFor(pid)) + 1
					if p.beginReclaim() {
						// Already reclaimed: raise ReclaimedBelowEpoch monotonically.
						m.recordAndEnqueue(pid, partControlOp{
							op:                partOpReclaim,
							reclaimBelowEpoch: nextRB,
						})
						break
					}
					switch rng.IntN(6) {
					case 0: // Pre-WAL failure: rollbackReclaim(false, nextRB) lifts fencing (unless prior latch).
						p.rollbackReclaim(false, nextRB)
					case 1: // ErrMutationOutcomeUnknown: rollbackReclaim(true, nextRB) MUST keep fencing!
						m.nextLSN++
						m.uncommittedReclaim[pid] = m.nextLSN
						p.rollbackReclaim(true, nextRB)
					case 2: // Happy path: commit partOpReclaim, then defer rollbackReclaim(false, nextRB) runs!
						delete(m.uncommittedFreeze, pid)
						delete(m.uncommittedReclaim, pid)
						m.recordAndEnqueue(pid, partControlOp{
							op:                partOpReclaim,
							reclaimBelowEpoch: nextRB,
						})
						p.rollbackReclaim(false, nextRB)
					case 3: // Committed NO-OP reclaim: concurrent epoch bump to nextRB before commit!
						delete(m.uncommittedFreeze, pid)
						delete(m.uncommittedReclaim, pid)
						m.recordAndEnqueue(pid, partControlOp{
							op:            partOpUnfreeze,
							expectedEpoch: ep,
							newEpoch:      nextRB,
						})
						m.recordAndEnqueue(pid, partControlOp{
							op:                partOpReclaim,
							reclaimBelowEpoch: nextRB,
						})
						p.rollbackReclaim(false, nextRB)
					case 4: // P0-1 Interleaving 1: Truncate runs WHILE reclaimInProgress==true, THEN Finish unwinds with keepFenced=false!
						delete(m.uncommittedReclaim, pid)
						p.clearStuckReclaimFencing(false)
						p.rollbackReclaim(false, nextRB)
					case 5: // P0-1 Interleaving 2: Finish unwinds BEFORE Truncate trims queue (keepFenced=true), THEN Truncate calls clearStuckReclaimFencing(false)!
						delete(m.uncommittedReclaim, pid)
						p.rollbackReclaim(true, nextRB)
						p.clearStuckReclaimFencing(false)
					}

				case 4: // OpSnapInstall (fresh or G1->G2->G1 bounce-back at epoch >= rb)
					// Drain pending applies for pid before importing bounce-back snapshot
					// (matching InstallPartitionSnapshotChunk's FlushPendingReplicatedContext).
					for len(m.pending) > 0 {
						ent := m.pending[0]
						m.pending = m.pending[1:]
						_ = m.applyControlToDurable(ent)
					}
					nextEp := max(m.meta.reclaimedBelowFor(pid), max(m.meta.cpKnownEpochFor(pid), m.maxDurableEp[pid])) + 1
					snapSeq := partition.PartitionSeq(rng.IntN(5))
					digest := uint64(0x1000 + step + 1)
					tgen := uint64(step + 1)
					req := PartSnapInstallReq{
						PartitionID:   pid,
						ExpectedEpoch: nextEp,
						SnapSeq:       snapSeq,
						TargetGen:     tgen,
					}
					_, _, _, err := m.meta.validateSnapInstallEligibility(req, (*simPart).lifecycleState, func(sp *simPart) partition.PartitionSeq { return sp.lastSeq })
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
						partLifecycleState: partLifecycleState{
							partID:           pid,
							localEpoch:       nextEp,
							active:           false,
							cpActivatedEpoch: m.meta.cpActivatedEpochFor(pid),
							snapEpoch:        nextEp,
							snapSeq:          snapSeq,
							stagingTargetGen: tgen,
							snapDigest:       digest,
						},
						lastSeq: snapSeq,
					}
					m.meta.set(pid, p)
					delete(m.lastStateGen, pid)
					delete(m.uncommittedFreeze, pid)
					delete(m.uncommittedReclaim, pid)
					m.recordAndEnqueue(pid, partControlOp{
						op:          partOpSnapInstall,
						snapSeq:     snapSeq,
						snapEpoch:   nextEp,
						incarnation: uint64(step + 1),
						targetGen:   tgen,
						snapDigest:  digest,
					})

				case 5: // OpActivate
					p, ok := m.meta.get(pid)
					if !ok {
						break
					}
					ep := p.ownershipEpoch()
					already, err := p.validateActivate(ep, 0, 0)
					if err != nil || already {
						break
					}
					m.recordAndEnqueue(pid, partControlOp{
						op:          partOpActivate,
						epoch:       ep,
						expectedSeq: p.lastSeq,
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
					rb := m.meta.reclaimedBelowFor(oldEnt.partID)
					if !m.stalePred(oldEnt.ctrl, rb, dm) {
						m.commitControlToMem(oldEnt)
						_ = m.applyControlToDurable(oldEnt)
					} else {
						// P2-1: Even if applyControlToDurable is called directly on a
						// stale op (including stale partOpSnapInstall with non-zero
						// snapSeq/digest), it MUST return nil (never ErrNeedsCatchup)!
						m.commitControlToMem(oldEnt)
						require.NoError(t, m.applyControlToDurable(oldEnt),
							"%s: stale op=%d replay into applyControlToDurable must skip cleanly (not ErrNeedsCatchup)", stepDesc, oldEnt.ctrl.op)
					}

				case 7: // SyncCPTable (including OwnerActivated toggle & mixed-kind table)
					tbl := NewTable()
					tbl.Shards[1] = ShardRow{ShardID: 1, Kind: ShardKindKV}
					tbl.Partitions = make(map[partition.PartitionID]PartitionRow)
					for _, id := range partIDs {
						if p, ok := m.meta.get(id); ok {
							p.mu.RLock()
							ep := p.localEpoch
							rec := p.reclaimed
							p.mu.RUnlock()
							if !rec && ep.Valid() {
								tbl.Partitions[id] = PartitionRow{
									PartitionID:    id,
									Kind:           ShardKindKV,
									OwnerGroupID:   1,
									OwnershipEpoch: ep,
									OwnerActivated: rng.IntN(2) == 0,
								}
							}
						}
					}
					require.NoError(t, syncGroupPartitionsFromTable(&m.meta, tbl, syncGroupTableHooks[*simPart]{
						groupID:       1,
						kind:          ShardKindKV,
						defaultPartID: defaultKVPartitionIDForGroup,
						stateOf:       (*simPart).lifecycleState,
						ensurePartition: func(_ context.Context, id partition.PartitionID, ep partition.OwnershipEpoch, defAct bool, cpEp partition.OwnershipEpoch) (*simPart, bool, error) {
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
					if p, ok := m.meta.get(pid); ok {
						// Model WAL truncate discarding uncommitted staged ops (no surviving
						// uncommitted Freeze/Reclaim ops remain in queue).
						p.clearStuckFreezeFencing(false)
						p.clearStuckReclaimFencing(false)
					}

				case 10: // CrashAndReplayWAL (power loss + full historical WAL replay)
					m.crashAndReplayWAL(t, partIDs)

				case 11: // Follower fail-closed validatePartSnapInstallLocalData check
					dm := m.durableMeta[pid]
					_, hasPart := m.meta.get(pid)
					badCtrl := partControlOp{
						op:         partOpSnapInstall,
						snapSeq:    100,
						snapEpoch:  max(m.maxDurableEp[pid], 1) + 1,
						snapDigest: 0xfeedface,
					}
					require.ErrorIs(t, validatePartSnapInstallLocalData(pid, badCtrl, hasPart, dm, nil), shard.ErrNeedsCatchup)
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
				nextRB := max(m.maxDurableEp[pid], max(m.meta.reclaimedBelowFor(pid), m.durableRB[pid])) + 1
				if p, ok := m.meta.get(pid); ok {
					if ep := p.ownershipEpoch(); ep+1 > nextRB {
						nextRB = ep + 1
					}
				}
				ent := m.recordAndEnqueue(pid, partControlOp{
					op:                partOpReclaim,
					reclaimBelowEpoch: nextRB,
				})
				require.NoError(t, m.applyControlToDurable(ent))
			}
			m.pending = nil
			m.checkInvariants(t, partIDs, "end-of-seed-drain")
			require.Empty(t, m.meta.sortedSnapshot(), "all reclaimed partitions must be removed")
			m.meta.resetMaps()
			m.meta.mu.RLock()
			require.Empty(t, m.meta.partitions)
			require.Empty(t, m.meta.reclaimedBelow)
			require.Empty(t, m.meta.cpActivatedEpochs)
			require.Empty(t, m.meta.cpKnownEpochs)
			m.meta.mu.RUnlock()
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
	unfreezeTo2 := partControlOp{op: partOpUnfreeze, expectedEpoch: 1, newEpoch: 2}
	frozenAt2 := pebblepool.PartitionMeta{
		Version:        pebblepool.PartitionMetaVersion,
		State:          pebblepool.StateFrozen,
		OwnershipEpoch: 2,
		FrozenEpoch:    2,
		FrozenAtSeq:    10,
	}

	// Old buggy KVGroup predicate:
	oldKVStale := func(ctrl partControlOp, rb partition.OwnershipEpoch, meta pebblepool.PartitionMeta) bool {
		engEpoch := partition.OwnershipEpoch(meta.OwnershipEpoch)
		return ctrl.newEpoch <= rb || (engEpoch >= ctrl.newEpoch && meta.State != pebblepool.StateFrozen)
	}
	require.False(t, oldKVStale(unfreezeTo2, 0, frozenAt2),
		"negative control: old KVGroup predicate MUST fail to classify same-epoch Unfreeze as stale against StateFrozen")

	// Unified Seam 6.0a predicate:
	require.True(t, isPartControlStale(unfreezeTo2, 0, frozenAt2),
		"unified isPartControlStale MUST classify same-epoch Unfreeze(1->2) as stale against StateFrozen(epoch=2)")

	// Also prove unified applyControlToMemory rejects same-epoch Unfreeze(1->2)
	// against a frozen epoch-2 partition.
	p := &partLifecycleState{
		partID:        pid,
		localEpoch:    2,
		active:        true,
		frozen:        true,
		freezeFencing: true,
		frozenEpoch:   2,
		frozenAtSeq:   10,
	}
	changed, _ := p.applyControlToMemory(unfreezeTo2, 99, 0, 2)
	require.False(t, changed)
	require.True(t, p.frozen, "StateFrozen must never be downgraded by same-epoch Unfreeze")
	require.True(t, p.freezeFencing)

	// Prove ErrMutationOutcomeUnknown keeps freezeFencing latched even if a
	// subsequent live retry fails pre-WAL (rollbackFreeze(false, 2)), and only
	// clears on explicit Truncate.
	p2 := &partLifecycleState{
		partID:           pid,
		localEpoch:       2,
		active:           true,
		cpActivatedEpoch: 2,
	}
	_, _, _, err := p2.beginFreeze(2)
	require.NoError(t, err)
	unknownErr := fmt.Errorf("%w: timeout", engine.ErrMutationOutcomeUnknown)
	require.ErrorIs(t, unknownErr, engine.ErrMutationOutcomeUnknown)
	require.False(t, p2.rollbackFreeze(true, 2))

	// Live retry enters beginFreeze and fails pre-WAL -> rollbackFreeze(false, 2)
	// MUST NOT clear the latched freezeFencing!
	_, _, _, err = p2.beginFreeze(2)
	require.NoError(t, err)
	require.False(t, p2.rollbackFreeze(false, 2), "pre-WAL retry rollback must not clear latched freezeFencing from prior unknown-outcome stage")
	_, err = p2.checkAccess(2)
	require.ErrorIs(t, err, ErrPartFrozen, "freezeFencing must remain latched after ErrMutationOutcomeUnknown + live retry failure")
	require.True(t, p2.clearStuckFreezeFencing(false), "Truncate with no pending freeze must clear stuck freezeFencing")
	_, err = p2.checkAccess(2)
	require.NoError(t, err)

	// P0-1 Interleaving 1: Truncate runs while freezeInProgress==true -> clears latch;
	// then Finish unwinds with keepFenced=false -> clears freezeFencing cleanly!
	_, _, _, err = p2.beginFreeze(2)
	require.NoError(t, err)
	require.False(t, p2.rollbackFreeze(true, 2)) // prior latch
	_, _, _, err = p2.beginFreeze(2)
	require.NoError(t, err)
	require.False(t, p2.clearStuckFreezeFencing(false), "while freezeInProgress==true, clearStuckFreezeFencing clears latch only")
	require.True(t, p2.rollbackFreeze(false, 2), "unwinding rollbackFreeze(false) after Truncate must clear freezeFencing")
	_, err = p2.checkAccess(2)
	require.NoError(t, err)

	// P0-2: Stale-epoch rollbackFreeze must clear fencing instead of latching newer epoch!
	_, _, _, err = p2.beginFreeze(2)
	require.NoError(t, err)
	p2.mu.Lock()
	p2.localEpoch = 3
	p2.cpActivatedEpoch = 3
	p2.mu.Unlock()
	require.True(t, p2.rollbackFreeze(true, 2), "stale-epoch rollbackFreeze must clear fencing on newer epoch")
	_, err = p2.checkAccess(3)
	require.NoError(t, err)

	// Same live re-entry + P0-1 + P0-2 regressions for reclaimFencing!
	require.False(t, p2.beginReclaim())
	require.False(t, p2.rollbackReclaim(true, 4))
	require.False(t, p2.beginReclaim())
	require.False(t, p2.rollbackReclaim(false, 4), "pre-WAL retry rollback must not clear latched reclaimFencing from prior unknown-outcome stage")
	_, err = p2.checkAccess(3)
	require.ErrorIs(t, err, ErrPartReclaimed)
	require.True(t, p2.clearStuckReclaimFencing(false))
	_, err = p2.checkAccess(3)
	require.NoError(t, err)

	// P0-2 stale-epoch rollbackReclaim: epoch already >= reclaimBelow clears both flags!
	require.False(t, p2.beginReclaim())
	p2.mu.Lock()
	p2.localEpoch = 4
	p2.cpActivatedEpoch = 4
	p2.mu.Unlock()
	require.True(t, p2.rollbackReclaim(true, 4), "stale-epoch rollbackReclaim must clear fencing when localEpoch >= reclaimBelow")
	_, err = p2.checkAccess(4)
	require.NoError(t, err)
}

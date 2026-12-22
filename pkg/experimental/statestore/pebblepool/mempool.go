package pebblepool

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"sort"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// MemPool is an in-memory parity implementation of Pool for embedded and
// deterministic simulation (DST) tests. It shares the exact physical keyspace
// layout, (groupID, partID) metadata isolation, monotonic incarnation allocator,
// handle invalidation, flush/crash durability boundary, and reclaim semantics
// of Pool.
type MemPool struct {
	class WorkloadClass
	dbs   []*MemDB

	closeMu lockrank.Mutex[lockrank.PebblePoolClose]
	closed  bool
}

// NewMemPool creates an in-memory MemPool with numDBs (1..8, default 1) DBs.
func NewMemPool(class WorkloadClass, numDBs int, tinyIngestMaxBytes int64, clock sys.Clock) (*MemPool, error) {
	if !class.Valid() {
		return nil, fmt.Errorf("%w: unsupported workload class %d", ErrInvalidConfig, class)
	}
	if numDBs == 0 {
		numDBs = MinNumDBs
	}
	if numDBs < MinNumDBs || numDBs > MaxNumDBs {
		return nil, fmt.Errorf("%w: NumDBs %d out of range [%d, %d]", ErrInvalidConfig, numDBs, MinNumDBs, MaxNumDBs)
	}
	if tinyIngestMaxBytes < 0 {
		return nil, fmt.Errorf("%w: TinyIngestMaxBytes must be >= 0", ErrInvalidConfig)
	}
	if tinyIngestMaxBytes == 0 {
		tinyIngestMaxBytes = DefaultTinyIngestMaxBytes
	}
	if clock == nil {
		clock = sys.NewRealClock()
	}
	dbs := make([]*MemDB, numDBs)
	for i := range numDBs {
		dbs[i] = newMemDB(class, i, tinyIngestMaxBytes, clock)
	}
	return &MemPool{
		class: class,
		dbs:   dbs,
	}, nil
}

func (p *MemPool) Class() WorkloadClass { return p.class }
func (p *MemPool) NumDBs() int          { return len(p.dbs) }
func (p *MemPool) DBForGroup(groupID uint32) *MemDB {
	return p.dbs[uint64(groupID)%uint64(len(p.dbs))]
}
func (p *MemPool) DBs() []*MemDB {
	out := make([]*MemDB, len(p.dbs))
	copy(out, p.dbs)
	return out
}

func (p *MemPool) CreatePartition(ctx context.Context, groupID uint32, partID partition.PartitionID, epoch uint64) (*MemPartitionHandle, error) {
	return p.DBForGroup(groupID).CreatePartition(ctx, groupID, partID, epoch)
}

func (p *MemPool) OpenPartition(groupID uint32, partID partition.PartitionID) (*MemPartitionHandle, error) {
	return p.DBForGroup(groupID).OpenPartition(groupID, partID)
}

func (p *MemPool) OpenOrCreatePartition(ctx context.Context, groupID uint32, partID partition.PartitionID, epoch uint64) (*MemPartitionHandle, error) {
	return p.DBForGroup(groupID).OpenOrCreatePartition(ctx, groupID, partID, epoch)
}

func (p *MemPool) RunReclaimOnce(ctx context.Context, compact bool) (ReclaimStats, error) {
	var total ReclaimStats
	for _, db := range p.dbs {
		st, err := db.RunReclaimOnce(ctx, compact)
		total.Scanned += st.Scanned
		total.Reclaimed += st.Reclaimed
		total.SkippedPinned += st.SkippedPinned
		total.SkippedActive += st.SkippedActive
		total.Compacted += st.Compacted
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (p *MemPool) Close() error {
	p.closeMu.Lock()
	if p.closed {
		p.closeMu.Unlock()
		return nil
	}
	p.closed = true
	p.closeMu.Unlock()
	for _, db := range p.dbs {
		_ = db.Close()
	}
	return nil
}

// MemDB is the in-memory equivalent of DB with explicit Flush/Crash semantics.
//
// Lock hierarchy (strict DAG enforced by internal/lockrank, never invert):
//
//	MemPartitionImporter.mu (PebblePoolImport) -> MemDB.incMu (PebblePoolInc) -> MemPartitionHandle.stateMu (PebblePoolState) -> MemDB.mu (PebblePoolMem)
//	MemPartitionHandle.applyMu (PebblePoolApply) -> MemDB.incMu (PebblePoolInc) -> MemPartitionHandle.stateMu (PebblePoolState) -> MemDB.mu (PebblePoolMem)
type MemDB struct {
	class              WorkloadClass
	index              int
	tinyIngestMaxBytes int64
	clock              sys.Clock

	// incMu guards handles, incStates, createdWriteSeq, nextIncarnation
	// allocation, create/open/hide/replace transitions (write lock), and
	// serializes against concurrent Apply (read lock).
	incMu           lockrank.RWMutex[lockrank.PebblePoolInc]
	handles         map[incKey]map[*MemPartitionHandle]struct{}
	incStates       map[incKey]*memPartitionIncState
	createdWriteSeq map[incKey]uint64

	writeSeq   atomic.Uint64
	flushedSeq atomic.Uint64

	mu              lockrank.RWMutex[lockrank.PebblePoolMem]
	closed          bool
	live            map[string][]byte
	durable         map[string][]byte
	nextIncarnation uint64
	incPins         map[incKey]int64
	groupLSNCache   map[uint32]*atomic.Uint64

	logicalHides          atomic.Uint64
	physicalReclaims      atomic.Uint64
	pendingReclaims       atomic.Int64
	lastLogicalHideNS     atomic.Int64
	lastPhysicalReclaimNS atomic.Int64

	onAfterIngestBeforeActivate func() error
	onBeforeFlush               func() error
}

func newMemDB(class WorkloadClass, index int, tinyIngestMaxBytes int64, clock sys.Clock) *MemDB {
	return &MemDB{
		class:              class,
		index:              index,
		tinyIngestMaxBytes: tinyIngestMaxBytes,
		clock:              clock,
		handles:            make(map[incKey]map[*MemPartitionHandle]struct{}),
		incStates:          make(map[incKey]*memPartitionIncState),
		createdWriteSeq:    make(map[incKey]uint64),
		live:               make(map[string][]byte),
		durable:            make(map[string][]byte),
		incPins:            make(map[incKey]int64),
		groupLSNCache:      make(map[uint32]*atomic.Uint64),
	}
}

func cloneKVMap(src map[string][]byte) map[string][]byte {
	dst := make(map[string][]byte, len(src))
	for k, v := range src {
		vc := make([]byte, len(v))
		copy(vc, v)
		dst[k] = vc
	}
	return dst
}

func (d *MemDB) pruneCreatedWriteSeqLocked() {
	if len(d.createdWriteSeq) == 0 {
		return
	}
	flushed := d.flushedSeq.Load()
	for k, seq := range d.createdWriteSeq {
		if seq <= flushed {
			delete(d.createdWriteSeq, k)
		}
	}
}

func (d *MemDB) openHandleLocked(groupID uint32, partID partition.PartitionID, meta PartitionMeta, createdWriteSeq uint64) (*MemPartitionHandle, error) {
	d.pruneCreatedWriteSeqLocked()
	k := incKey{partID: partID, inc: meta.Incarnation}
	if createdWriteSeq > 0 {
		d.createdWriteSeq[k] = createdWriteSeq
	} else if seq := d.createdWriteSeq[k]; seq > 0 {
		createdWriteSeq = seq
	}

	st := d.incStates[k]
	if st == nil {
		var err error
		st, err = newMemPartitionIncState(partID, meta, createdWriteSeq)
		if err != nil {
			return nil, err
		}
		d.incStates[k] = st
	} else if createdWriteSeq > st.createdWriteSeq {
		st.stateMu.Lock()
		if createdWriteSeq > st.createdWriteSeq {
			st.createdWriteSeq = createdWriteSeq
		}
		st.stateMu.Unlock()
	}

	h := &MemPartitionHandle{
		db:      d,
		groupID: groupID,
		partID:  partID,
		shared:  st,
	}
	set := d.handles[k]
	if set == nil {
		set = make(map[*MemPartitionHandle]struct{}, 1)
		d.handles[k] = set
	}
	set[h] = struct{}{}
	return h, nil
}

func (d *MemDB) unregisterHandleLocked(h *MemPartitionHandle) {
	k := incKey{partID: h.partID, inc: h.shared.incarnation}
	if set := d.handles[k]; set != nil {
		delete(set, h)
		if len(set) == 0 {
			delete(d.handles, k)
			delete(d.incStates, k)
		}
	}
	d.pruneCreatedWriteSeqLocked()
}

func (d *MemDB) hideIncStateLocked(partID partition.PartitionID, inc uint64) *memPartitionIncState {
	st := d.incStates[incKey{partID: partID, inc: inc}]
	if st == nil {
		return nil
	}
	st.stateMu.Lock()
	transitioned := !st.hidden
	if transitioned {
		st.hidden = true
	}
	st.stateMu.Unlock()
	if !transitioned {
		return nil
	}
	return st
}

func restoreMemHiddenIncStateLocked(st *memPartitionIncState) {
	if st == nil {
		return
	}
	st.stateMu.Lock()
	st.hidden = false
	st.stateMu.Unlock()
}

func (d *MemDB) Class() WorkloadClass { return d.class }
func (d *MemDB) Index() int           { return d.index }

func (d *MemDB) NextIncarnation() uint64 {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.nextIncarnation
}

func (d *MemDB) PinnedCount() int64 {
	d.mu.RLock()
	defer d.mu.RUnlock()
	var total int64
	for _, n := range d.incPins {
		total += n
	}
	return total
}

func (d *MemDB) ReclaimMetrics() ReclaimMetrics {
	return ReclaimMetrics{
		LogicalHides:          d.logicalHides.Load(),
		PhysicalReclaims:      d.physicalReclaims.Load(),
		PendingReclaims:       d.pendingReclaims.Load(),
		LastLogicalHideNS:     d.lastLogicalHideNS.Load(),
		LastPhysicalReclaimNS: d.lastPhysicalReclaimNS.Load(),
	}
}

// Flush makes all current live state durable (equivalent to DB.Flush).
func (d *MemDB) Flush() error {
	return d.FlushContext(context.Background())
}

// FlushContext makes all current live state durable.
func (d *MemDB) FlushContext(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if hook := d.onBeforeFlush; hook != nil {
		if err := hook(); err != nil {
			return err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ErrClosed
	}
	d.durable = cloneKVMap(d.live)
	advanceAtomicMax(&d.flushedSeq, d.writeSeq.Load())
	return nil
}

// Crash simulates an abrupt power loss: discards all unflushed live writes,
// restores live state from durable, clears volatile pins, invalidates pre-crash
// handles, and recovers nextIncarnation and pendingReclaims from durable state
// (including defense-in-depth orphan detection across [0x03] data prefixes).
func (d *MemDB) Crash() error {
	d.incMu.Lock()
	defer d.incMu.Unlock()

	for _, st := range d.incStates {
		st.stateMu.Lock()
		st.hidden = true
		st.stateMu.Unlock()
	}
	d.handles = make(map[incKey]map[*MemPartitionHandle]struct{})
	d.incStates = make(map[incKey]*memPartitionIncState)
	d.createdWriteSeq = make(map[incKey]uint64)

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ErrClosed
	}
	d.live = cloneKVMap(d.durable)
	d.incPins = make(map[incKey]int64)
	d.groupLSNCache = make(map[uint32]*atomic.Uint64)
	advanceAtomicMax(&d.flushedSeq, d.writeSeq.Load())

	var (
		maxInc     uint64
		counterInc uint64
		hasCounter bool
	)
	if raw, ok := d.live[string(counterKey)]; ok {
		c, err := decodeCounterVal(raw)
		if err != nil {
			return err
		}
		maxInc = c
		counterInc = c
		hasCounter = true
	}
	var pending int64
	activeSet := make(map[incKey]struct{})
	reclaimSet := make(map[incKey]struct{})
	dataIncs := make(map[incKey]struct{})
	for k, v := range d.live {
		kb := []byte(k)
		if len(kb) == 0 {
			continue
		}
		switch kb[0] {
		case nsPartMeta:
			_, pid, err := DecodePartMetaKey(kb)
			if err != nil {
				return err
			}
			m, err := DecodePartMeta(v)
			if err != nil {
				return err
			}
			if m.Incarnation > maxInc {
				maxInc = m.Incarnation
			}
			if m.State != StateDeleted {
				activeSet[incKey{partID: pid, inc: m.Incarnation}] = struct{}{}
			}
		case nsReclaim:
			pid, inc, err := DecodeReclaimKey(kb)
			if err != nil {
				return err
			}
			if inc > maxInc {
				maxInc = inc
			}
			reclaimSet[incKey{partID: pid, inc: inc}] = struct{}{}
			pending++
		case nsData:
			if len(kb) < DataPrefixLen {
				return fmt.Errorf("%w: invalid data key length %d", ErrInvalidKey, len(kb))
			}
			pid := partition.PartitionID(binary.BigEndian.Uint64(kb[1:9]))
			inc := binary.BigEndian.Uint64(kb[9:17])
			if inc > maxInc {
				maxInc = inc
			}
			if pid.Valid() && ValidIncarnation(inc) {
				dataIncs[incKey{partID: pid, inc: inc}] = struct{}{}
			}
		}
	}

	var orphans []incKey
	for ik := range dataIncs {
		if _, active := activeSet[ik]; !active {
			if _, queued := reclaimSet[ik]; !queued {
				reclaimSet[ik] = struct{}{}
				orphans = append(orphans, ik)
			}
		}
	}
	if len(orphans) > 0 || (maxInc > 0 && (!hasCounter || maxInc > counterInc)) {
		if maxInc > 0 {
			var cBuf [counterValLen]byte
			cv := slices.Clone(encodeCounterVal(&cBuf, maxInc))
			d.live[string(counterKey)] = cv
			d.durable[string(counterKey)] = slices.Clone(cv)
		}
		var rkBuf [ReclaimKeyLen]byte
		var rvBuf [reclaimValLen]byte
		nowNS := d.clock.Now().UnixNano()
		for _, ik := range orphans {
			rk, err := EncodeReclaimKey(&rkBuf, ik.partID, ik.inc)
			if err != nil {
				return err
			}
			rv := slices.Clone(encodeReclaimVal(&rvBuf, ReclaimReasonRetired, nowNS))
			d.live[string(rk)] = rv
			d.durable[string(rk)] = slices.Clone(rv)
		}
		pending += int64(len(orphans))
	}

	d.nextIncarnation = maxInc
	d.pendingReclaims.Store(pending)
	return nil
}

func (d *MemDB) Close() error {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	return nil
}

func (d *MemDB) ReadGroupMeta(groupID uint32) (GroupMeta, bool, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return GroupMeta{}, false, ErrClosed
	}
	var kBuf [GroupMetaKeyLen]byte
	raw, ok := d.live[string(EncodeGroupMetaKey(&kBuf, groupID))]
	if !ok {
		return GroupMeta{}, false, nil
	}
	m, err := DecodeGroupMeta(raw)
	if err != nil {
		return GroupMeta{}, false, err
	}
	return m, true, nil
}

// SetGroupAppliedLSN writes [0x00][groupID] = GroupMeta{AppliedGroupLSN: lsn}
// in MemDB without mutating any partition data keys.
func (d *MemDB) SetGroupAppliedLSN(groupID uint32, lsn uint64) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ErrClosed
	}
	var gkBuf [GroupMetaKeyLen]byte
	var gvBuf [groupMetaValLen]byte
	d.live[string(EncodeGroupMetaKey(&gkBuf, groupID))] = slices.Clone(EncodeGroupMeta(&gvBuf, GroupMeta{AppliedGroupLSN: lsn}))
	entry := d.groupLSNCache[groupID]
	if entry == nil {
		entry = new(atomic.Uint64)
		d.groupLSNCache[groupID] = entry
	}
	entry.Store(lsn)
	return nil
}

// CachedGroupAppliedLSN returns the cached [0x00][groupID] AppliedGroupLSN for
// groupID in MemDB, seeding lazily from live state on first access.
func (d *MemDB) CachedGroupAppliedLSN(groupID uint32) (uint64, error) {
	d.mu.RLock()
	if d.closed {
		d.mu.RUnlock()
		return 0, ErrClosed
	}
	entry := d.groupLSNCache[groupID]
	d.mu.RUnlock()
	if entry != nil {
		return entry.Load(), nil
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return 0, ErrClosed
	}
	if entry = d.groupLSNCache[groupID]; entry != nil {
		return entry.Load(), nil
	}
	var seeded uint64
	var kBuf [GroupMetaKeyLen]byte
	if raw, ok := d.live[string(EncodeGroupMetaKey(&kBuf, groupID))]; ok {
		gm, err := DecodeGroupMeta(raw)
		if err != nil {
			return 0, err
		}
		seeded = gm.AppliedGroupLSN
	}
	entry = new(atomic.Uint64)
	entry.Store(seeded)
	d.groupLSNCache[groupID] = entry
	return seeded, nil
}

func (d *MemDB) writeGroupLSNIfHigherLocked(groupID uint32, lsn uint64) {
	if lsn == 0 {
		return
	}
	var gkBuf [GroupMetaKeyLen]byte
	gk := string(EncodeGroupMetaKey(&gkBuf, groupID))
	entry := d.groupLSNCache[groupID]
	if entry == nil {
		var seeded uint64
		if raw, ok := d.live[gk]; ok {
			if gm, err := DecodeGroupMeta(raw); err == nil {
				seeded = gm.AppliedGroupLSN
			}
		}
		entry = new(atomic.Uint64)
		entry.Store(seeded)
		d.groupLSNCache[groupID] = entry
	}
	if lsn > entry.Load() {
		var gvBuf [groupMetaValLen]byte
		d.live[gk] = slices.Clone(EncodeGroupMeta(&gvBuf, GroupMeta{AppliedGroupLSN: lsn}))
		entry.Store(lsn)
	}
}

func (d *MemDB) ReadPartitionMeta(groupID uint32, partID partition.PartitionID) (PartitionMeta, bool, error) {
	if !partID.Valid() {
		return PartitionMeta{}, false, partition.ErrInvalidPartitionID
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return PartitionMeta{}, false, ErrClosed
	}
	return d.readPartMetaLocked(groupID, partID)
}

func (d *MemDB) readPartMetaLocked(groupID uint32, partID partition.PartitionID) (PartitionMeta, bool, error) {
	var kBuf [PartMetaKeyLen]byte
	raw, ok := d.live[string(EncodePartMetaKey(&kBuf, groupID, partID))]
	if !ok {
		return PartitionMeta{}, false, nil
	}
	m, err := DecodePartMeta(raw)
	if err != nil {
		return PartitionMeta{}, false, err
	}
	return m, true, nil
}

func (d *MemDB) ListPartitions(groupID uint32) ([]PartitionEntry, error) {
	return d.listPartitions(groupID, false)
}

func (d *MemDB) ListAllPartitions(groupID uint32) ([]PartitionEntry, error) {
	return d.listPartitions(groupID, true)
}

func (d *MemDB) listPartitions(groupID uint32, includeDeleted bool) ([]PartitionEntry, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return nil, ErrClosed
	}
	var out []PartitionEntry
	for k, v := range d.live {
		kb := []byte(k)
		if len(kb) != PartMetaKeyLen || kb[0] != nsPartMeta {
			continue
		}
		gid, pid, err := DecodePartMetaKey(kb)
		if err != nil {
			return nil, err
		}
		if gid != groupID {
			continue
		}
		m, err := DecodePartMeta(v)
		if err != nil {
			return nil, err
		}
		if !includeDeleted && m.State == StateDeleted {
			continue
		}
		out = append(out, PartitionEntry{GroupID: gid, PartitionID: pid, Meta: m})
	}
	slices.SortFunc(out, func(a, b PartitionEntry) int {
		if a.PartitionID < b.PartitionID {
			return -1
		}
		if a.PartitionID > b.PartitionID {
			return 1
		}
		return 0
	})
	return out, nil
}

func (d *MemDB) CreatePartition(_ context.Context, groupID uint32, partID partition.PartitionID, epoch uint64) (*MemPartitionHandle, error) {
	if !partID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	d.incMu.Lock()
	defer d.incMu.Unlock()

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, ErrClosed
	}
	existing, found, err := d.readPartMetaLocked(groupID, partID)
	if err != nil {
		d.mu.Unlock()
		return nil, err
	}
	if found && existing.State != StateDeleted {
		d.mu.Unlock()
		return nil, fmt.Errorf("%w: group=%d part=%d", ErrPartitionExists, groupID, partID)
	}
	meta, createSeq, err := d.createPartitionMetaLocked(groupID, partID, epoch)
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return d.openHandleLocked(groupID, partID, meta, createSeq)
}

func (d *MemDB) OpenPartition(groupID uint32, partID partition.PartitionID) (*MemPartitionHandle, error) {
	if !partID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	d.incMu.Lock()
	defer d.incMu.Unlock()

	d.mu.RLock()
	if d.closed {
		d.mu.RUnlock()
		return nil, ErrClosed
	}
	meta, found, err := d.readPartMetaLocked(groupID, partID)
	d.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	if !found || meta.State == StateDeleted {
		return nil, fmt.Errorf("%w: group=%d part=%d", ErrPartitionNotFound, groupID, partID)
	}
	return d.openHandleLocked(groupID, partID, meta, 0)
}

func (d *MemDB) OpenOrCreatePartition(_ context.Context, groupID uint32, partID partition.PartitionID, epoch uint64) (*MemPartitionHandle, error) {
	if !partID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	d.incMu.Lock()
	defer d.incMu.Unlock()

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, ErrClosed
	}
	existing, found, err := d.readPartMetaLocked(groupID, partID)
	if err != nil {
		d.mu.Unlock()
		return nil, err
	}
	if found && existing.State != StateDeleted {
		d.mu.Unlock()
		return d.openHandleLocked(groupID, partID, existing, 0)
	}
	meta, createSeq, err := d.createPartitionMetaLocked(groupID, partID, epoch)
	d.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return d.openHandleLocked(groupID, partID, meta, createSeq)
}

func (d *MemDB) createPartitionMetaLocked(groupID uint32, partID partition.PartitionID, epoch uint64) (PartitionMeta, uint64, error) {
	if d.nextIncarnation >= math.MaxUint64-1 {
		return PartitionMeta{}, 0, ErrIncarnationExhaust
	}
	existing, found, err := d.readPartMetaLocked(groupID, partID)
	if err != nil {
		return PartitionMeta{}, 0, err
	}
	inc := d.nextIncarnation + 1
	d.nextIncarnation = inc
	meta := PartitionMeta{
		Version:        PartitionMetaVersion,
		State:          StateActive,
		Incarnation:    inc,
		OwnershipEpoch: epoch,
	}
	if found && existing.ReclaimedBelowEpoch > meta.ReclaimedBelowEpoch {
		meta.ReclaimedBelowEpoch = existing.ReclaimedBelowEpoch
	}
	var cBuf [counterValLen]byte
	var mkBuf [PartMetaKeyLen]byte
	var mvBuf [partMetaValLen]byte
	mv, err := EncodePartMeta(&mvBuf, meta)
	if err != nil {
		return PartitionMeta{}, 0, err
	}
	d.live[string(counterKey)] = slices.Clone(encodeCounterVal(&cBuf, inc))
	d.live[string(EncodePartMetaKey(&mkBuf, groupID, partID))] = slices.Clone(mv)
	seq := d.writeSeq.Add(1)
	return meta, seq, nil
}

// RecordPartitionTombstone mirrors DB.RecordPartitionTombstone on MemDB.
func (d *MemDB) RecordPartitionTombstone(_ context.Context, groupID uint32, partID partition.PartitionID, reclaimedBelowEpoch uint64) error {
	if !partID.Valid() {
		return partition.ErrInvalidPartitionID
	}
	if reclaimedBelowEpoch == 0 {
		return nil
	}
	d.incMu.Lock()
	defer d.incMu.Unlock()

	var (
		existing PartitionMeta
		found    bool
	)
	if err := func() error {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.closed {
			return ErrClosed
		}
		var err error
		existing, found, err = d.readPartMetaLocked(groupID, partID)
		if err != nil {
			return err
		}
		var (
			meta        PartitionMeta
			bumpCounter bool
			inc         uint64
		)
		if found {
			if existing.ReclaimedBelowEpoch >= reclaimedBelowEpoch {
				return nil
			}
			meta = existing
			meta.Version = PartitionMetaVersion
			meta.ReclaimedBelowEpoch = reclaimedBelowEpoch
		} else {
			if d.nextIncarnation >= math.MaxUint64-1 {
				return ErrIncarnationExhaust
			}
			inc = d.nextIncarnation + 1
			d.nextIncarnation = inc
			bumpCounter = true
			meta = PartitionMeta{
				Version:             PartitionMetaVersion,
				State:               StateDeleted,
				Incarnation:         inc,
				ReclaimedBelowEpoch: reclaimedBelowEpoch,
			}
		}
		var mkBuf [PartMetaKeyLen]byte
		var mvBuf [partMetaValLen]byte
		mv, err := EncodePartMeta(&mvBuf, meta)
		if err != nil {
			return err
		}
		if bumpCounter {
			var cBuf [counterValLen]byte
			d.live[string(counterKey)] = slices.Clone(encodeCounterVal(&cBuf, inc))
		}
		d.live[string(EncodePartMetaKey(&mkBuf, groupID, partID))] = slices.Clone(mv)
		d.writeSeq.Add(1)
		return nil
	}(); err != nil {
		return err
	}

	if found && existing.State != StateDeleted {
		if st := d.incStates[incKey{partID: partID, inc: existing.Incarnation}]; st != nil {
			st.stateMu.Lock()
			if reclaimedBelowEpoch > st.meta.ReclaimedBelowEpoch {
				st.meta.ReclaimedBelowEpoch = reclaimedBelowEpoch
			}
			st.stateMu.Unlock()
		}
	}
	return nil
}

// ClearGroupTombstones mirrors DB.ClearGroupTombstones on MemDB.
func (d *MemDB) ClearGroupTombstones(_ context.Context, groupID uint32) error {
	d.incMu.Lock()
	defer d.incMu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ErrClosed
	}
	for k, v := range d.live {
		kb := []byte(k)
		if len(kb) != PartMetaKeyLen || kb[0] != nsPartMeta {
			continue
		}
		gid, _, err := DecodePartMetaKey(kb)
		if err != nil {
			return err
		}
		if gid != groupID {
			continue
		}
		m, err := DecodePartMeta(v)
		if err != nil {
			return err
		}
		if m.State == StateDeleted {
			delete(d.live, k)
		}
	}
	return nil
}

func (d *MemDB) pinLocked(partID partition.PartitionID, inc uint64) {
	d.incPins[incKey{partID: partID, inc: inc}]++
}

func (d *MemDB) unpin(partID partition.PartitionID, inc uint64) {
	d.mu.Lock()
	k := incKey{partID: partID, inc: inc}
	if d.incPins[k] <= 1 {
		delete(d.incPins, k)
	} else {
		d.incPins[k]--
	}
	d.mu.Unlock()
}

type memPartitionIncState struct {
	applyMu applyMutex

	incarnation uint64
	prefix      [DataPrefixLen]byte
	upper       [DataPrefixLen]byte

	stateMu         lockrank.RWMutex[lockrank.PebblePoolState]
	meta            PartitionMeta
	hidden          bool
	createdWriteSeq uint64
}

func newMemPartitionIncState(partID partition.PartitionID, meta PartitionMeta, createdWriteSeq uint64) (*memPartitionIncState, error) {
	lower, err := DataLowerBound(partID, meta.Incarnation)
	if err != nil {
		return nil, err
	}
	upper, err := DataUpperBound(partID, meta.Incarnation)
	if err != nil {
		return nil, err
	}
	st := &memPartitionIncState{
		incarnation:     meta.Incarnation,
		meta:            meta,
		hidden:          meta.State == StateDeleted,
		createdWriteSeq: createdWriteSeq,
	}
	copy(st.prefix[:], lower)
	copy(st.upper[:], upper)
	return st, nil
}

// MemPartitionHandle mirrors PartitionHandle on MemDB.
type MemPartitionHandle struct {
	db      *MemDB
	groupID uint32
	partID  partition.PartitionID
	shared  *memPartitionIncState

	// Guarded by shared.applyMu:
	hideApplied        bool
	hideFlushed        bool
	hideReclaimedEpoch uint64
	hideGroupLSN       uint64

	// Guarded by shared.stateMu:
	closed bool
}

func newMemPartitionHandle(d *MemDB, groupID uint32, partID partition.PartitionID, meta PartitionMeta) (*MemPartitionHandle, error) {
	st, err := newMemPartitionIncState(partID, meta, 0)
	if err != nil {
		return nil, err
	}
	return &MemPartitionHandle{
		db:      d,
		groupID: groupID,
		partID:  partID,
		shared:  st,
	}, nil
}

func (h *MemPartitionHandle) DB() *MemDB                         { return h.db }
func (h *MemPartitionHandle) GroupID() uint32                    { return h.groupID }
func (h *MemPartitionHandle) PartitionID() partition.PartitionID { return h.partID }
func (h *MemPartitionHandle) Incarnation() uint64 {
	h.shared.stateMu.RLock()
	defer h.shared.stateMu.RUnlock()
	return h.shared.incarnation
}
func (h *MemPartitionHandle) Meta() PartitionMeta {
	h.shared.stateMu.RLock()
	defer h.shared.stateMu.RUnlock()
	return h.shared.meta
}

func (h *MemPartitionHandle) Close() error {
	h.shared.applyMu.Lock()
	defer h.shared.applyMu.Unlock()

	h.db.incMu.Lock()
	h.shared.stateMu.Lock()
	if h.closed {
		h.shared.stateMu.Unlock()
		h.db.incMu.Unlock()
		return nil
	}
	h.closed = true
	h.shared.stateMu.Unlock()
	h.db.unregisterHandleLocked(h)
	h.db.incMu.Unlock()
	return nil
}

type memOpKind uint8

const (
	memOpSet memOpKind = 1
	memOpDel memOpKind = 2
	memOpDR  memOpKind = 3
)

type memOp struct {
	kind  memOpKind
	key   []byte
	end   []byte
	value []byte
}

// MemPartitionWriter stages prefix-isolated writes for MemPartitionHandle.Apply.
type MemPartitionWriter struct {
	prefix [DataPrefixLen]byte
	upper  [DataPrefixLen]byte
	ops    []memOp
}

func (w *MemPartitionWriter) Set(logicalKey, val []byte) error {
	pk := EncodeDataKey(nil, w.prefix, logicalKey)
	vc := make([]byte, len(val))
	copy(vc, val)
	w.ops = append(w.ops, memOp{kind: memOpSet, key: pk, value: vc})
	return nil
}

func (w *MemPartitionWriter) Delete(logicalKey []byte) error {
	pk := EncodeDataKey(nil, w.prefix, logicalKey)
	w.ops = append(w.ops, memOp{kind: memOpDel, key: pk})
	return nil
}

func (w *MemPartitionWriter) DeleteRange(startLogical, endLogical []byte) error {
	start := EncodeDataKey(nil, w.prefix, startLogical)
	var end []byte
	if endLogical == nil {
		end = slices.Clone(w.upper[:])
	} else {
		end = EncodeDataKey(nil, w.prefix, endLogical)
	}
	cmp := bytes.Compare(start, end)
	if cmp > 0 {
		return fmt.Errorf("%w: DeleteRange start > end", ErrInvalidKey)
	}
	if cmp == 0 {
		return nil
	}
	w.ops = append(w.ops, memOp{kind: memOpDR, key: start, end: end})
	return nil
}

func applyMemOpsLocked(m map[string][]byte, ops []memOp) {
	for _, op := range ops {
		switch op.kind {
		case memOpSet:
			m[string(op.key)] = op.value
		case memOpDel:
			delete(m, string(op.key))
		case memOpDR:
			for k := range m {
				kb := []byte(k)
				if bytes.Compare(kb, op.key) >= 0 && bytes.Compare(kb, op.end) < 0 {
					delete(m, k)
				}
			}
		}
	}
}

func (h *MemPartitionHandle) Apply(fn func(w *MemPartitionWriter) error, meta PartitionMeta, groupAppliedLSN uint64) error {
	h.shared.applyMu.Lock()
	defer h.shared.applyMu.Unlock()

	h.db.incMu.RLock()
	defer h.db.incMu.RUnlock()

	h.shared.stateMu.RLock()
	if h.closed {
		h.shared.stateMu.RUnlock()
		return ErrClosed
	}
	if h.shared.hidden {
		h.shared.stateMu.RUnlock()
		return ErrPartitionDeleted
	}
	inc := h.shared.incarnation
	prefix := h.shared.prefix
	upper := h.shared.upper
	curMeta := h.shared.meta
	h.shared.stateMu.RUnlock()

	merged, err := mergeApplyMeta(curMeta, inc, meta, groupAppliedLSN)
	if err != nil {
		return err
	}
	meta = merged

	var w MemPartitionWriter
	w.prefix = prefix
	w.upper = upper
	if fn != nil {
		if err := fn(&w); err != nil {
			return err
		}
	}

	var mkBuf [PartMetaKeyLen]byte
	var mvBuf [partMetaValLen]byte
	mv, err := EncodePartMeta(&mvBuf, meta)
	if err != nil {
		return err
	}

	h.db.mu.Lock()
	if h.db.closed {
		h.db.mu.Unlock()
		return ErrClosed
	}
	applyMemOpsLocked(h.db.live, w.ops)
	h.db.live[string(EncodePartMetaKey(&mkBuf, h.groupID, h.partID))] = slices.Clone(mv)
	if groupAppliedLSN > 0 {
		h.db.writeGroupLSNIfHigherLocked(h.groupID, groupAppliedLSN)
	}
	h.db.writeSeq.Add(1)
	h.db.mu.Unlock()

	h.shared.stateMu.Lock()
	h.shared.meta = meta
	h.shared.stateMu.Unlock()
	return nil
}

// MemGroupPartitionApply describes one partition's mutations and updated
// PartitionMeta to apply atomically inside MemDB.ApplyGroupOps.
type MemGroupPartitionApply struct {
	Handle *MemPartitionHandle
	Fn     func(w *MemPartitionWriter) error
	Meta   PartitionMeta
}

// ApplyGroupOps mirrors DB.ApplyGroupOps on MemDB: atomically applies
// mutations and PartitionMeta updates across multiple MemPartitionHandles
// belonging to (d, groupID) and monotonically updates [0x00][groupID] under
// one MemDB.mu lock.
func (d *MemDB) ApplyGroupOps(groupID uint32, groupAppliedLSN uint64, ops []MemGroupPartitionApply) error {
	if len(ops) == 0 {
		if groupAppliedLSN == 0 {
			return nil
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.closed {
			return ErrClosed
		}
		d.writeGroupLSNIfHigherLocked(groupID, groupAppliedLSN)
		return nil
	}

	if len(ops) == 1 {
		h := ops[0].Handle
		if h == nil || h.db != d || h.groupID != groupID {
			return fmt.Errorf("%w: handle does not belong to (db, group=%d)", ErrInvalidGroupBatch, groupID)
		}
		return h.Apply(ops[0].Fn, ops[0].Meta, groupAppliedLSN)
	}

	var orderBuf [16]int
	var order []int
	if len(ops) <= len(orderBuf) {
		order = orderBuf[:len(ops)]
	} else {
		order = make([]int, len(ops))
	}
	for i := range ops {
		h := ops[i].Handle
		if h == nil || h.db != d || h.groupID != groupID {
			return fmt.Errorf("%w: handle does not belong to (db, group=%d)", ErrInvalidGroupBatch, groupID)
		}
		order[i] = i
	}
	for i := 1; i < len(order); i++ {
		idx := order[i]
		pid := ops[idx].Handle.partID
		j := i - 1
		for j >= 0 && ops[order[j]].Handle.partID > pid {
			order[j+1] = order[j]
			j--
		}
		order[j+1] = idx
	}
	for i := 1; i < len(order); i++ {
		if ops[order[i-1]].Handle.partID == ops[order[i]].Handle.partID {
			return fmt.Errorf("%w: duplicate partition %d", ErrInvalidGroupBatch, ops[order[i]].Handle.partID)
		}
	}

	locked := 0
	defer func() {
		for i := locked - 1; i >= 0; i-- {
			if i == 0 {
				ops[order[i]].Handle.shared.applyMu.Unlock()
			} else {
				ops[order[i]].Handle.shared.applyMu.unlockOrdered()
			}
		}
	}()
	for i, idx := range order {
		if i == 0 {
			ops[idx].Handle.shared.applyMu.Lock()
		} else {
			ops[idx].Handle.shared.applyMu.lockOrdered(ops[order[i-1]].Handle.partID, ops[idx].Handle.partID)
		}
		locked++
	}

	d.incMu.RLock()
	defer d.incMu.RUnlock()

	type memOpState struct {
		prefix  [DataPrefixLen]byte
		upper   [DataPrefixLen]byte
		merged  PartitionMeta
		writer  MemPartitionWriter
		metaKey [PartMetaKeyLen]byte
		metaVal [partMetaValLen]byte
		mvLen   int
	}
	var statesBuf [16]memOpState
	var states []memOpState
	if len(order) <= len(statesBuf) {
		states = statesBuf[:len(order)]
	} else {
		states = make([]memOpState, len(order))
	}

	// Validate all handles and merge metadata before executing any Fn callbacks.
	for k, idx := range order {
		h := ops[idx].Handle
		h.shared.stateMu.RLock()
		if h.closed {
			h.shared.stateMu.RUnlock()
			return ErrClosed
		}
		if h.shared.hidden {
			h.shared.stateMu.RUnlock()
			return ErrPartitionDeleted
		}
		inc := h.shared.incarnation
		prefix := h.shared.prefix
		upper := h.shared.upper
		curMeta := h.shared.meta
		h.shared.stateMu.RUnlock()

		merged, err := mergeApplyMeta(curMeta, inc, ops[idx].Meta, groupAppliedLSN)
		if err != nil {
			return err
		}
		states[k].prefix = prefix
		states[k].upper = upper
		states[k].merged = merged
	}

	// Stage all mutations and encode metadata before taking d.mu so any error
	// aborts atomically without touching d.live.
	for k, idx := range order {
		op := &ops[idx]
		st := &states[k]
		if op.Fn != nil {
			st.writer.prefix = st.prefix
			st.writer.upper = st.upper
			if err := op.Fn(&st.writer); err != nil {
				return err
			}
		}
		EncodePartMetaKey(&st.metaKey, groupID, op.Handle.partID)
		mv, err := EncodePartMeta(&st.metaVal, st.merged)
		if err != nil {
			return err
		}
		st.mvLen = len(mv)
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrClosed
	}
	for k := range states {
		st := &states[k]
		applyMemOpsLocked(d.live, st.writer.ops)
		d.live[string(st.metaKey[:])] = slices.Clone(st.metaVal[:st.mvLen])
	}
	if groupAppliedLSN > 0 {
		d.writeGroupLSNIfHigherLocked(groupID, groupAppliedLSN)
	}
	d.writeSeq.Add(1)
	d.mu.Unlock()

	for k, idx := range order {
		h := ops[idx].Handle
		h.shared.stateMu.Lock()
		h.shared.meta = states[k].merged
		h.shared.stateMu.Unlock()
	}
	return nil
}

// ApplyControlMeta mirrors PartitionHandle.ApplyControlMeta on MemPartitionHandle.
func (h *MemPartitionHandle) ApplyControlMeta(meta PartitionMeta, groupAppliedLSN uint64) error {
	h.shared.applyMu.Lock()
	defer h.shared.applyMu.Unlock()

	h.db.incMu.RLock()
	defer h.db.incMu.RUnlock()

	h.shared.stateMu.RLock()
	if h.closed {
		h.shared.stateMu.RUnlock()
		return ErrClosed
	}
	if h.shared.hidden {
		h.shared.stateMu.RUnlock()
		return ErrPartitionDeleted
	}
	inc := h.shared.incarnation
	curMeta := h.shared.meta
	h.shared.stateMu.RUnlock()

	merged, err := mergeControlMeta(curMeta, inc, meta, groupAppliedLSN)
	if err != nil {
		return err
	}
	meta = merged

	var mkBuf [PartMetaKeyLen]byte
	var mvBuf [partMetaValLen]byte
	mv, err := EncodePartMeta(&mvBuf, meta)
	if err != nil {
		return err
	}

	h.db.mu.Lock()
	if h.db.closed {
		h.db.mu.Unlock()
		return ErrClosed
	}
	h.db.live[string(EncodePartMetaKey(&mkBuf, h.groupID, h.partID))] = slices.Clone(mv)
	if groupAppliedLSN > 0 {
		h.db.writeGroupLSNIfHigherLocked(h.groupID, groupAppliedLSN)
	}
	h.db.writeSeq.Add(1)
	h.db.mu.Unlock()

	h.shared.stateMu.Lock()
	h.shared.meta = meta
	h.shared.stateMu.Unlock()
	return nil
}

// Unfreeze mirrors PartitionHandle.Unfreeze on MemPartitionHandle.
func (h *MemPartitionHandle) Unfreeze(newEpoch uint64, groupAppliedLSN uint64) error {
	if newEpoch == 0 {
		return fmt.Errorf("%w: unfreeze requires non-zero epoch", ErrStaleEpoch)
	}
	return h.ApplyControlMeta(PartitionMeta{
		State:          StateActive,
		OwnershipEpoch: newEpoch,
	}, groupAppliedLSN)
}

// IngestSortedSST mirrors PartitionHandle.IngestSortedSST on MemPartitionHandle.
func (h *MemPartitionHandle) IngestSortedSST(
	ctx context.Context,
	iter EntryIterator,
	opts IngestOptions,
) (IngestStats, error) {
	if h == nil {
		return IngestStats{}, fmt.Errorf("%w: nil partition handle", ErrInvalidArg)
	}
	if iter == nil {
		return IngestStats{}, fmt.Errorf("%w: nil entry iterator", ErrInvalidArg)
	}
	if opts.MaxSSTBytes < 0 {
		return IngestStats{}, fmt.Errorf("%w: MaxSSTBytes must be >= 0", ErrInvalidArg)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return IngestStats{}, err
	}

	maxSSTBytes := opts.MaxSSTBytes
	if maxSSTBytes == 0 {
		maxSSTBytes = DefaultMaxIngestSSTBytes
	}

	// Initial liveness check (DAG: stateMu -> db.mu).
	h.shared.stateMu.RLock()
	if h.closed {
		h.shared.stateMu.RUnlock()
		return IngestStats{}, ErrPartitionClosed
	}
	if h.shared.hidden || h.shared.meta.State == StateDeleted {
		h.shared.stateMu.RUnlock()
		return IngestStats{}, ErrPartitionDeleted
	}
	if h.shared.meta.State == StateFrozen {
		h.shared.stateMu.RUnlock()
		return IngestStats{}, ErrPartitionFrozen
	}
	capturedInc := h.shared.incarnation
	prefix := h.shared.prefix
	createdWriteSeq := h.shared.createdWriteSeq
	h.db.mu.RLock()
	dbClosed := h.db.closed
	h.db.mu.RUnlock()
	h.shared.stateMu.RUnlock()
	if dbClosed {
		return IngestStats{}, ErrClosed
	}

	// Consume and validate sorted iterator off-lock.
	var (
		entries   []Entry
		hasPrev   bool
		lastKey   []byte
		iterSteps uint64
	)
	for iter.Next() {
		if iterSteps&63 == 0 {
			if err := ctx.Err(); err != nil {
				return IngestStats{}, err
			}
		}
		iterSteps++

		lk := iter.Key()
		if len(lk) == 0 {
			return IngestStats{}, fmt.Errorf("%w: empty logical key", ErrInvalidArg)
		}
		if hasPrev && bytes.Compare(lastKey, lk) >= 0 {
			return IngestStats{}, fmt.Errorf("%w (%w): prev=%x cur=%x", ErrOutOfOrderKey, ErrInvalidArg, lastKey, lk)
		}
		kCopy := slices.Clone(lk)
		vCopy := slices.Clone(iter.Value())
		entries = append(entries, Entry{Key: kCopy, Value: vCopy})
		lastKey = kCopy
		hasPrev = true
	}
	if err := iter.Err(); err != nil {
		return IngestStats{}, err
	}
	if err := ctx.Err(); err != nil {
		return IngestStats{}, err
	}
	if len(entries) == 0 {
		return IngestStats{}, nil
	}

	// P0-1 crash safety: ensure [0x04] = inc and [0x01][groupID][partID] are
	// durable BEFORE any [0x03][partID][inc] SST commits to durable storage.
	var preFlushes uint64
	if createdWriteSeq > 0 && h.db.flushedSeq.Load() < createdWriteSeq {
		if err := h.db.FlushContext(ctx); err != nil {
			return IngestStats{}, err
		}
		preFlushes = 1
	}

	var (
		kept               []Entry
		filteredDeletes    uint64
		keptBytes          uint64
		sstCount           int
		memOverlaps        int
		hasOverlap         bool
		appliedDeleteBatch bool
	)

	if err := func() error {
		// Serialize against Apply / Hide / Close / replacement following DAG:
		// applyMu -> incMu -> stateMu -> db.mu.
		h.shared.applyMu.Lock()
		defer h.shared.applyMu.Unlock()

		h.db.incMu.RLock()
		defer h.db.incMu.RUnlock()

		h.shared.stateMu.RLock()
		if h.closed {
			h.shared.stateMu.RUnlock()
			return ErrPartitionClosed
		}
		if h.shared.hidden || h.shared.meta.State == StateDeleted {
			h.shared.stateMu.RUnlock()
			return ErrPartitionDeleted
		}
		if h.shared.meta.State == StateFrozen {
			h.shared.stateMu.RUnlock()
			return ErrPartitionFrozen
		}
		if h.shared.incarnation != capturedInc {
			gotInc := h.shared.incarnation
			h.shared.stateMu.RUnlock()
			return fmt.Errorf("%w: captured inc=%d current inc=%d", ErrIncarnationMismatch, capturedInc, gotInc)
		}
		h.shared.stateMu.RUnlock()

		if err := ctx.Err(); err != nil {
			return err
		}

		var (
			sortedDBDeletes [][]byte
			sortedExcludes  [][]byte
			mergedRanges    []KeyRange
		)
		if opts.PostBuildDeletes != nil {
			sortedDBDeletes = sortAndDedupKeys(opts.PostBuildDeletes())
		}
		if opts.PostBuildExcludeKeys != nil {
			sortedExcludes = mergeSortedUniqueKeys(sortAndDedupKeys(opts.PostBuildExcludeKeys()), sortedDBDeletes)
		} else {
			sortedExcludes = sortedDBDeletes
		}
		if opts.PostBuildExcludeRanges != nil {
			mergedRanges = normalizeKeyRanges(opts.PostBuildExcludeRanges())
		}

		var sstFileSize int64
		if len(sortedExcludes) == 0 && len(mergedRanges) == 0 {
			kept = entries
		} else {
			kept = make([]Entry, 0, len(entries))
			delIdx := 0
			rngIdx := 0
			for _, e := range entries {
				for delIdx < len(sortedExcludes) && bytes.Compare(sortedExcludes[delIdx], e.Key) < 0 {
					delIdx++
				}
				for rngIdx < len(mergedRanges) && mergedRanges[rngIdx].End != nil && bytes.Compare(mergedRanges[rngIdx].End, e.Key) <= 0 {
					rngIdx++
				}
				excludedByPoint := delIdx < len(sortedExcludes) && bytes.Equal(sortedExcludes[delIdx], e.Key)
				excludedByRange := rngIdx < len(mergedRanges) && bytes.Compare(mergedRanges[rngIdx].Start, e.Key) <= 0
				if excludedByPoint || excludedByRange {
					filteredDeletes++
					continue
				}
				kept = append(kept, e)
			}
		}
		for _, e := range kept {
			entrySize := int64(DataPrefixLen + len(e.Key) + len(e.Value))
			if sstCount == 0 || sstFileSize >= maxSSTBytes {
				sstCount++
				sstFileSize = 0
			}
			sstFileSize += entrySize
			keptBytes += uint64(entrySize)
		}

		// Check ctx.Err() before mutating MemDB so canceled calls leave state untouched.
		if err := ctx.Err(); err != nil {
			return err
		}

		h.db.mu.Lock()
		if h.db.closed {
			h.db.mu.Unlock()
			return ErrClosed
		}

		if len(kept) > 0 {
			minPhys := EncodeDataKey(nil, prefix, kept[0].Key)
			maxPhys := EncodeDataKey(nil, prefix, kept[len(kept)-1].Key)
			for k, lv := range h.db.live {
				kb := []byte(k)
				if bytes.Compare(kb, minPhys) >= 0 && bytes.Compare(kb, maxPhys) <= 0 {
					dv, ok := h.db.durable[k]
					if !ok || !bytes.Equal(lv, dv) {
						hasOverlap = true
						break
					}
				}
			}
			if !hasOverlap {
				for k := range h.db.durable {
					kb := []byte(k)
					if bytes.Compare(kb, minPhys) >= 0 && bytes.Compare(kb, maxPhys) <= 0 {
						if _, ok := h.db.live[k]; !ok {
							hasOverlap = true
							break
						}
					}
				}
			}

			var pkBuf []byte
			for _, e := range kept {
				pkBuf = EncodeDataKey(pkBuf[:0], prefix, e.Key)
				ks := string(pkBuf)
				h.db.live[ks] = slices.Clone(e.Value)
				if !hasOverlap {
					h.db.durable[ks] = slices.Clone(e.Value)
				}
			}
			if hasOverlap {
				memOverlaps = 1
				h.db.writeSeq.Add(1)
			}
		}

		if opts.ApplyPostBuildDeletesToDB && len(sortedDBDeletes) > 0 {
			var pkBuf []byte
			for _, lk := range sortedDBDeletes {
				pkBuf = EncodeDataKey(pkBuf[:0], prefix, lk)
				delete(h.db.live, string(pkBuf))
				appliedDeleteBatch = true
			}
			if appliedDeleteBatch {
				h.db.writeSeq.Add(1)
			}
		}
		h.db.mu.Unlock()
		return nil
	}(); err != nil {
		return IngestStats{}, err
	}

	st := IngestStats{
		Committed:        true,
		SSTCount:         sstCount,
		KeyCount:         uint64(len(kept)),
		BytesWritten:     keptBytes,
		FilteredDeletes:  filteredDeletes,
		MemtableOverlaps: memOverlaps,
		MemtableFlushes:  preFlushes,
	}
	if hasOverlap || appliedDeleteBatch {
		if err := h.db.FlushContext(context.WithoutCancel(ctx)); err != nil {
			return st, err
		}
		st.MemtableFlushes++
	}
	return st, nil
}

func (h *MemPartitionHandle) GetInto(dst, logicalKey []byte) ([]byte, bool, error) {
	v, ok, err := h.Get(logicalKey)
	if err != nil || !ok {
		return dst, false, err
	}
	return append(dst, v...), true, nil
}

func (h *MemPartitionHandle) GetView(logicalKey []byte, fn func(val []byte) error) (bool, error) {
	v, ok, err := h.Get(logicalKey)
	if err != nil || !ok {
		return false, err
	}
	return true, fn(v[:len(v):len(v)])
}

func (h *MemPartitionHandle) Get(logicalKey []byte) ([]byte, bool, error) {
	// Acquire h.db.mu.RLock while still holding h.shared.stateMu.RLock (matching DAG
	// stateMu -> db.mu) so concurrent HideAndScheduleReclaim + RunReclaimOnce
	// cannot delete keys mid-Get.
	h.shared.stateMu.RLock()
	defer h.shared.stateMu.RUnlock()
	if h.closed {
		return nil, false, ErrClosed
	}
	if h.shared.hidden {
		return nil, false, ErrPartitionDeleted
	}
	pk := EncodeDataKey(nil, h.shared.prefix, logicalKey)

	h.db.mu.RLock()
	defer h.db.mu.RUnlock()
	if h.db.closed {
		return nil, false, ErrClosed
	}
	v, ok := h.db.live[string(pk)]
	if !ok {
		return nil, false, nil
	}
	out := make([]byte, len(v))
	copy(out, v)
	return out, true, nil
}

// MemPartitionIter is a strictly bounded in-memory iterator.
type MemPartitionIter struct {
	db      *MemDB
	partID  partition.PartitionID
	inc     uint64
	entries []Entry // logical keys & values sorted ascending
	idx     int
	ownsPin bool
	closed  atomic.Bool
}

func buildMemEntries(kv map[string][]byte, lower, upper []byte) []Entry {
	var out []Entry
	for k, v := range kv {
		kb := []byte(k)
		if bytes.Compare(kb, lower) >= 0 && bytes.Compare(kb, upper) < 0 {
			lk := make([]byte, len(kb)-DataPrefixLen)
			copy(lk, kb[DataPrefixLen:])
			vc := make([]byte, len(v))
			copy(vc, v)
			out = append(out, Entry{Key: lk, Value: vc})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return bytes.Compare(out[i].Key, out[j].Key) < 0
	})
	return out
}

func (h *MemPartitionHandle) NewIter(lowerLogical, upperLogical []byte) (*MemPartitionIter, error) {
	h.shared.stateMu.RLock()
	if h.closed {
		h.shared.stateMu.RUnlock()
		return nil, ErrClosed
	}
	if h.shared.hidden {
		h.shared.stateMu.RUnlock()
		return nil, ErrPartitionDeleted
	}
	inc := h.shared.incarnation
	prefix := h.shared.prefix
	upperBound := h.shared.upper

	h.db.mu.Lock()
	if h.db.closed {
		h.db.mu.Unlock()
		h.shared.stateMu.RUnlock()
		return nil, ErrClosed
	}
	h.db.pinLocked(h.partID, inc)
	lower, upper := clampIterBounds(prefix, upperBound, lowerLogical, upperLogical)
	entries := buildMemEntries(h.db.live, lower, upper)
	h.db.mu.Unlock()
	h.shared.stateMu.RUnlock()

	return &MemPartitionIter{
		db:      h.db,
		partID:  h.partID,
		inc:     inc,
		entries: entries,
		idx:     -1,
		ownsPin: true,
	}, nil
}

func (it *MemPartitionIter) First() bool {
	if len(it.entries) == 0 {
		it.idx = -1
		return false
	}
	it.idx = 0
	return true
}

func (it *MemPartitionIter) Last() bool {
	if len(it.entries) == 0 {
		it.idx = -1
		return false
	}
	it.idx = len(it.entries) - 1
	return true
}

func (it *MemPartitionIter) Next() bool {
	if it.idx < 0 || it.idx+1 >= len(it.entries) {
		it.idx = len(it.entries)
		return false
	}
	it.idx++
	return true
}

func (it *MemPartitionIter) Prev() bool {
	if it.idx <= 0 || it.idx >= len(it.entries) {
		it.idx = -1
		return false
	}
	it.idx--
	return true
}

func (it *MemPartitionIter) SeekGE(logicalKey []byte) bool {
	i := sort.Search(len(it.entries), func(i int) bool {
		return bytes.Compare(it.entries[i].Key, logicalKey) >= 0
	})
	it.idx = i
	return i < len(it.entries)
}

func (it *MemPartitionIter) SeekLT(logicalKey []byte) bool {
	i := sort.Search(len(it.entries), func(i int) bool {
		return bytes.Compare(it.entries[i].Key, logicalKey) >= 0
	})
	if i == 0 {
		it.idx = -1
		return false
	}
	it.idx = i - 1
	return true
}

func (it *MemPartitionIter) Valid() bool {
	return it.idx >= 0 && it.idx < len(it.entries)
}

func (it *MemPartitionIter) LogicalKey() []byte {
	k := it.entries[it.idx].Key
	return k[:len(k):len(k)]
}

func (it *MemPartitionIter) Value() []byte {
	v := it.entries[it.idx].Value
	return v[:len(v):len(v)]
}

func (it *MemPartitionIter) Error() error { return nil }

func (it *MemPartitionIter) Close() error {
	if !it.closed.CompareAndSwap(false, true) {
		return nil
	}
	if it.ownsPin {
		it.db.unpin(it.partID, it.inc)
	}
	return nil
}

// MemPartitionSnapshot is a consistent in-memory snapshot pinned to an incarnation.
type MemPartitionSnapshot struct {
	db      *MemDB
	groupID uint32
	partID  partition.PartitionID
	inc     uint64
	prefix  [DataPrefixLen]byte
	upper   [DataPrefixLen]byte
	kv      map[string][]byte
	closed  atomic.Bool
}

func (h *MemPartitionHandle) NewSnapshot() (*MemPartitionSnapshot, error) {
	h.shared.stateMu.RLock()
	if h.closed {
		h.shared.stateMu.RUnlock()
		return nil, ErrClosed
	}
	if h.shared.hidden {
		h.shared.stateMu.RUnlock()
		return nil, ErrPartitionDeleted
	}
	inc := h.shared.incarnation
	prefix := h.shared.prefix
	upper := h.shared.upper

	h.db.mu.Lock()
	if h.db.closed {
		h.db.mu.Unlock()
		h.shared.stateMu.RUnlock()
		return nil, ErrClosed
	}
	h.db.pinLocked(h.partID, inc)
	kv := cloneKVMap(h.db.live)
	h.db.mu.Unlock()
	h.shared.stateMu.RUnlock()

	return &MemPartitionSnapshot{
		db:      h.db,
		groupID: h.groupID,
		partID:  h.partID,
		inc:     inc,
		prefix:  prefix,
		upper:   upper,
		kv:      kv,
	}, nil
}

func (s *MemPartitionSnapshot) ReadMeta() (PartitionMeta, error) {
	if s.closed.Load() {
		return PartitionMeta{}, ErrClosed
	}
	var kBuf [PartMetaKeyLen]byte
	raw, ok := s.kv[string(EncodePartMetaKey(&kBuf, s.groupID, s.partID))]
	if !ok {
		return PartitionMeta{}, ErrPartitionNotFound
	}
	m, err := DecodePartMeta(raw)
	if err != nil {
		return PartitionMeta{}, err
	}
	if m.State == StateDeleted || m.Incarnation != s.inc {
		return PartitionMeta{}, ErrPartitionDeleted
	}
	return m, nil
}

func (s *MemPartitionSnapshot) Get(logicalKey []byte) ([]byte, bool, error) {
	if s.closed.Load() {
		return nil, false, ErrClosed
	}
	pk := EncodeDataKey(nil, s.prefix, logicalKey)
	v, ok := s.kv[string(pk)]
	if !ok {
		return nil, false, nil
	}
	out := make([]byte, len(v))
	copy(out, v)
	return out, true, nil
}

func (s *MemPartitionSnapshot) NewIter(lowerLogical, upperLogical []byte) (*MemPartitionIter, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	lower, upper := clampIterBounds(s.prefix, s.upper, lowerLogical, upperLogical)
	return &MemPartitionIter{
		db:      s.db,
		partID:  s.partID,
		inc:     s.inc,
		entries: buildMemEntries(s.kv, lower, upper),
		idx:     -1,
		ownsPin: false,
	}, nil
}

func (s *MemPartitionSnapshot) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.db.unpin(s.partID, s.inc)
	return nil
}

func (h *MemPartitionHandle) HideAndScheduleReclaim(ctx context.Context) error {
	return h.HideAndScheduleReclaimWithMeta(ctx, 0, 0)
}

// HideAndScheduleReclaimWithMeta mirrors PartitionHandle.HideAndScheduleReclaimWithMeta.
func (h *MemPartitionHandle) HideAndScheduleReclaimWithMeta(ctx context.Context, reclaimedBelowEpoch uint64, groupAppliedLSN uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	start := h.db.clock.MonoNow()

	h.shared.applyMu.Lock()
	defer h.shared.applyMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	h.shared.stateMu.RLock()
	isClosed := h.closed
	isHidden := h.shared.hidden
	h.shared.stateMu.RUnlock()

	if isClosed {
		return ErrClosed
	}
	if h.hideApplied {
		if h.hideFlushed {
			return nil
		}
		if reclaimedBelowEpoch > h.hideReclaimedEpoch || groupAppliedLSN > h.hideGroupLSN {
			if err := h.applyHideRetryMetaUpdate(reclaimedBelowEpoch, groupAppliedLSN); err != nil {
				return err
			}
		}
		if err := h.db.FlushContext(ctx); err != nil {
			return err
		}
		h.hideFlushed = true
		durNS := int64(h.db.clock.MonoNow() - start)
		h.db.logicalHides.Add(1)
		h.db.lastLogicalHideNS.Store(durNS)
		return nil
	}
	if isHidden {
		return ErrPartitionDeleted
	}

	if err := func() error {
		h.db.incMu.Lock()
		defer h.db.incMu.Unlock()

		h.shared.stateMu.RLock()
		if h.closed {
			h.shared.stateMu.RUnlock()
			return ErrClosed
		}
		if h.shared.hidden {
			h.shared.stateMu.RUnlock()
			return ErrPartitionDeleted
		}
		oldInc := h.shared.incarnation
		deletedMeta := h.shared.meta
		h.shared.stateMu.RUnlock()

		h.db.mu.Lock()
		if h.db.closed {
			h.db.mu.Unlock()
			return ErrClosed
		}
		persisted, found, err := h.db.readPartMetaLocked(h.groupID, h.partID)
		h.db.mu.Unlock()
		if err != nil {
			return err
		}
		if !found || persisted.State == StateDeleted {
			h.db.hideIncStateLocked(h.partID, oldInc)
			h.shared.stateMu.Lock()
			h.shared.hidden = true
			h.shared.stateMu.Unlock()
			return ErrPartitionDeleted
		}
		if persisted.Incarnation != oldInc {
			h.db.hideIncStateLocked(h.partID, oldInc)
			h.shared.stateMu.Lock()
			h.shared.hidden = true
			h.shared.stateMu.Unlock()
			return fmt.Errorf("%w: handle inc=%d persisted inc=%d", ErrIncarnationMismatch, oldInc, persisted.Incarnation)
		}

		deletedMeta.Version = PartitionMetaVersion
		deletedMeta.State = StateDeleted
		if reclaimedBelowEpoch > deletedMeta.ReclaimedBelowEpoch {
			deletedMeta.ReclaimedBelowEpoch = reclaimedBelowEpoch
		}
		if persisted.ReclaimedBelowEpoch > deletedMeta.ReclaimedBelowEpoch {
			deletedMeta.ReclaimedBelowEpoch = persisted.ReclaimedBelowEpoch
		}
		if groupAppliedLSN > deletedMeta.AppliedGroupLSN {
			deletedMeta.AppliedGroupLSN = groupAppliedLSN
		}

		var mkBuf [PartMetaKeyLen]byte
		var mvBuf [partMetaValLen]byte
		mv, err := EncodePartMeta(&mvBuf, deletedMeta)
		if err != nil {
			return err
		}
		var rkBuf [ReclaimKeyLen]byte
		var rvBuf [reclaimValLen]byte
		rk, err := EncodeReclaimKey(&rkBuf, h.partID, oldInc)
		if err != nil {
			return err
		}

		transitioned := h.db.hideIncStateLocked(h.partID, oldInc)
		applied := false
		defer func() {
			if !applied {
				restoreMemHiddenIncStateLocked(transitioned)
			}
		}()

		h.db.mu.Lock()
		if h.db.closed {
			h.db.mu.Unlock()
			return ErrClosed
		}
		h.db.live[string(EncodePartMetaKey(&mkBuf, h.groupID, h.partID))] = slices.Clone(mv)
		h.db.live[string(rk)] = slices.Clone(encodeReclaimVal(&rvBuf, ReclaimReasonRetired, h.db.clock.Now().UnixNano()))
		if groupAppliedLSN > 0 {
			h.db.writeGroupLSNIfHigherLocked(h.groupID, groupAppliedLSN)
		}
		h.db.writeSeq.Add(1)
		h.db.mu.Unlock()

		applied = true
		h.shared.stateMu.Lock()
		h.shared.hidden = true
		h.shared.meta = deletedMeta
		h.shared.stateMu.Unlock()
		h.hideApplied = true
		h.hideReclaimedEpoch = deletedMeta.ReclaimedBelowEpoch
		h.hideGroupLSN = groupAppliedLSN
		return nil
	}(); err != nil {
		return err
	}

	h.db.pendingReclaims.Add(1)
	if err := h.db.FlushContext(ctx); err != nil {
		return err
	}

	h.hideFlushed = true
	durNS := int64(h.db.clock.MonoNow() - start)
	h.db.logicalHides.Add(1)
	h.db.lastLogicalHideNS.Store(durNS)
	return nil
}

func (h *MemPartitionHandle) applyHideRetryMetaUpdate(reclaimedBelowEpoch uint64, groupAppliedLSN uint64) error {
	h.db.incMu.Lock()
	defer h.db.incMu.Unlock()

	oldInc := h.shared.incarnation
	var (
		persisted     PartitionMeta
		found         bool
		updatedMeta   PartitionMeta
		wrotePartMeta bool
		syncLiveState *memPartitionIncState
	)
	if err := func() error {
		h.db.mu.Lock()
		defer h.db.mu.Unlock()
		if h.db.closed {
			return ErrClosed
		}
		var err error
		persisted, found, err = h.db.readPartMetaLocked(h.groupID, h.partID)
		if err != nil {
			return err
		}
		if found {
			updatedMeta = persisted
			updatedMeta.Version = PartitionMetaVersion
			if persisted.Incarnation == oldInc && persisted.State == StateDeleted {
				if reclaimedBelowEpoch > updatedMeta.ReclaimedBelowEpoch {
					updatedMeta.ReclaimedBelowEpoch = reclaimedBelowEpoch
					wrotePartMeta = true
				}
				if groupAppliedLSN > updatedMeta.AppliedGroupLSN {
					updatedMeta.AppliedGroupLSN = groupAppliedLSN
					wrotePartMeta = true
				}
			} else if reclaimedBelowEpoch > updatedMeta.ReclaimedBelowEpoch {
				updatedMeta.ReclaimedBelowEpoch = reclaimedBelowEpoch
				wrotePartMeta = true
				if persisted.State != StateDeleted {
					syncLiveState = h.db.incStates[incKey{partID: h.partID, inc: persisted.Incarnation}]
				}
			}
			if wrotePartMeta {
				var mkBuf [PartMetaKeyLen]byte
				var mvBuf [partMetaValLen]byte
				mv, err := EncodePartMeta(&mvBuf, updatedMeta)
				if err != nil {
					return err
				}
				h.db.live[string(EncodePartMetaKey(&mkBuf, h.groupID, h.partID))] = slices.Clone(mv)
			}
		}
		if groupAppliedLSN > h.hideGroupLSN {
			h.db.writeGroupLSNIfHigherLocked(h.groupID, groupAppliedLSN)
		}
		if wrotePartMeta || groupAppliedLSN > h.hideGroupLSN {
			h.db.writeSeq.Add(1)
		}
		return nil
	}(); err != nil {
		return err
	}

	if wrotePartMeta {
		if persisted.Incarnation == oldInc && persisted.State == StateDeleted {
			h.shared.stateMu.Lock()
			h.shared.meta = updatedMeta
			h.shared.stateMu.Unlock()
		} else if syncLiveState != nil {
			syncLiveState.stateMu.Lock()
			if updatedMeta.ReclaimedBelowEpoch > syncLiveState.meta.ReclaimedBelowEpoch {
				syncLiveState.meta.ReclaimedBelowEpoch = updatedMeta.ReclaimedBelowEpoch
			}
			syncLiveState.stateMu.Unlock()
		}
	}
	if reclaimedBelowEpoch > h.hideReclaimedEpoch {
		h.hideReclaimedEpoch = reclaimedBelowEpoch
	}
	if groupAppliedLSN > h.hideGroupLSN {
		h.hideGroupLSN = groupAppliedLSN
	}
	return nil
}

// MemDurablePartitionExport holds one partition's metadata and sorted logical
// KV pairs exported atomically from MemDB's durable snapshot.
type MemDurablePartitionExport struct {
	PartitionID partition.PartitionID
	Meta        PartitionMeta
	Entries     []Entry
}

// ExportMemGroupDurable exports GroupMeta and all non-deleted partitions (plus
// deleted tombstones in deletedMetas) for groupID from a single atomic read of
// d.durable under d.mu.RLock(), preventing torn cross-partition snapshots.
func (d *MemDB) ExportMemGroupDurable(ctx context.Context, groupID uint32) (GroupMeta, []MemDurablePartitionExport, []PartitionEntry, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return GroupMeta{}, nil, nil, err
		}
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return GroupMeta{}, nil, nil, ErrClosed
	}

	var gm GroupMeta
	var gkBuf [GroupMetaKeyLen]byte
	if raw, ok := d.durable[string(EncodeGroupMetaKey(&gkBuf, groupID))]; ok {
		decoded, err := DecodeGroupMeta(raw)
		if err != nil {
			return GroupMeta{}, nil, nil, err
		}
		gm = decoded
	}

	var (
		active  []MemDurablePartitionExport
		deleted []PartitionEntry
	)
	for k, v := range d.durable {
		kb := []byte(k)
		if len(kb) != PartMetaKeyLen || kb[0] != nsPartMeta {
			continue
		}
		gid, pid, err := DecodePartMetaKey(kb)
		if err != nil {
			return GroupMeta{}, nil, nil, err
		}
		if gid != groupID {
			continue
		}
		m, err := DecodePartMeta(v)
		if err != nil {
			return GroupMeta{}, nil, nil, err
		}
		if m.State == StateDeleted {
			deleted = append(deleted, PartitionEntry{GroupID: gid, PartitionID: pid, Meta: m})
			continue
		}
		active = append(active, MemDurablePartitionExport{
			PartitionID: pid,
			Meta:        m,
		})
	}
	slices.SortFunc(active, func(a, b MemDurablePartitionExport) int {
		if a.PartitionID < b.PartitionID {
			return -1
		}
		if a.PartitionID > b.PartitionID {
			return 1
		}
		return 0
	})
	slices.SortFunc(deleted, func(a, b PartitionEntry) int {
		if a.PartitionID < b.PartitionID {
			return -1
		}
		if a.PartitionID > b.PartitionID {
			return 1
		}
		return 0
	})

	type partLookup struct {
		idx int
		inc uint64
	}
	byPart := make(map[partition.PartitionID]partLookup, len(active))
	for i := range active {
		byPart[active[i].PartitionID] = partLookup{idx: i, inc: active[i].Meta.Incarnation}
	}

	for k, v := range d.durable {
		if len(k) < DataPrefixLen || k[0] != nsData {
			continue
		}
		pid := partition.PartitionID(binary.BigEndian.Uint64([]byte(k[1:9])))
		pl, ok := byPart[pid]
		if !ok {
			continue
		}
		inc := binary.BigEndian.Uint64([]byte(k[9:17]))
		if inc != pl.inc {
			continue
		}
		active[pl.idx].Entries = append(active[pl.idx].Entries, Entry{
			Key:   []byte(k[DataPrefixLen:]),
			Value: slices.Clone(v),
		})
	}
	for i := range active {
		slices.SortFunc(active[i].Entries, func(a, b Entry) int {
			return bytes.Compare(a.Key, b.Key)
		})
	}
	return gm, active, deleted, nil
}

// ExportMemPartition mirrors ExportPartition on MemPartitionHandle.
func ExportMemPartition(
	ctx context.Context,
	handle *MemPartitionHandle,
	fn func(logicalKey, val []byte) error,
) (PartitionMeta, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if handle == nil {
		return PartitionMeta{}, fmt.Errorf("%w: nil partition handle", ErrInvalidConfig)
	}
	if fn == nil {
		return PartitionMeta{}, fmt.Errorf("%w: nil export callback", ErrInvalidConfig)
	}
	if err := ctx.Err(); err != nil {
		return PartitionMeta{}, err
	}

	snap, err := handle.NewSnapshot()
	if err != nil {
		return PartitionMeta{}, err
	}
	defer func() { _ = snap.Close() }()

	meta, err := snap.ReadMeta()
	if err != nil {
		return PartitionMeta{}, err
	}
	if meta.State == StateDeleted {
		return PartitionMeta{}, ErrPartitionDeleted
	}
	if meta.Incarnation != snap.inc {
		return PartitionMeta{}, fmt.Errorf("%w: snapshot inc=%d meta inc=%d", ErrIncarnationMismatch, snap.inc, meta.Incarnation)
	}

	it, err := snap.NewIter(nil, nil)
	if err != nil {
		return PartitionMeta{}, err
	}
	defer func() { _ = it.Close() }()

	for ok := it.First(); ok; ok = it.Next() {
		if err := ctx.Err(); err != nil {
			return PartitionMeta{}, err
		}
		if err := fn(it.LogicalKey(), it.Value()); err != nil {
			return PartitionMeta{}, err
		}
	}
	return meta, nil
}

// ImportMemPartition mirrors ImportPartition on MemDB, including crash-safe
// staging pre-registration, SST durability semantics, handle invalidation, and
// tiny-partition fast path.
func ImportMemPartition(
	ctx context.Context,
	db *MemDB,
	groupID uint32,
	partID partition.PartitionID,
	meta PartitionMeta,
	iter EntryIterator,
) (ImportStats, error) {
	return ImportMemPartitionWithOptions(ctx, db, groupID, partID, meta, iter, ImportOptions{})
}

// MemPartitionImporter mirrors PartitionImporter on MemDB.
type MemPartitionImporter struct {
	mu      lockrank.Mutex[lockrank.PebblePoolImport]
	db      *MemDB
	groupID uint32
	partID  partition.PartitionID

	dstInc uint64
	prefix [DataPrefixLen]byte
	rk     string

	tinyMaxBytes    int64
	maxSSTFileBytes int64

	closed       bool
	spilled      bool
	hasPrev      bool
	lastKey      []byte
	entryCount   uint64
	totalBytes   int64
	tinyEntries  []Entry
	sstEntries   []Entry
	sstFiles     int
	sstFileBytes int64
}

// NewMemPartitionImporter reserves a fresh monotonic staging incarnation
// (persisting [0x04] + [0x02][partID][dstInc] durably) and returns a streaming
// MemPartitionImporter for (groupID, partID).
func (d *MemDB) NewMemPartitionImporter(
	ctx context.Context,
	groupID uint32,
	partID partition.PartitionID,
) (*MemPartitionImporter, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if d == nil {
		return nil, fmt.Errorf("%w: nil MemDB", ErrInvalidConfig)
	}
	if !partID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	d.incMu.Lock()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		d.incMu.Unlock()
		return nil, ErrClosed
	}
	if d.nextIncarnation >= math.MaxUint64-1 {
		d.mu.Unlock()
		d.incMu.Unlock()
		return nil, ErrIncarnationExhaust
	}
	dstInc := d.nextIncarnation + 1
	d.nextIncarnation = dstInc
	d.pinLocked(partID, dstInc)

	var cBuf [counterValLen]byte
	var rkBuf [ReclaimKeyLen]byte
	var rvBuf [reclaimValLen]byte
	rk, err := EncodeReclaimKey(&rkBuf, partID, dstInc)
	if err != nil {
		delete(d.incPins, incKey{partID: partID, inc: dstInc})
		d.mu.Unlock()
		d.incMu.Unlock()
		return nil, err
	}
	rkStr := string(rk)
	d.live[string(counterKey)] = slices.Clone(encodeCounterVal(&cBuf, dstInc))
	d.live[rkStr] = slices.Clone(encodeReclaimVal(&rvBuf, ReclaimReasonStaging, d.clock.Now().UnixNano()))
	d.writeSeq.Add(1)
	d.durable = cloneKVMap(d.live)
	advanceAtomicMax(&d.flushedSeq, d.writeSeq.Load())
	d.mu.Unlock()
	d.incMu.Unlock()
	d.pendingReclaims.Add(1)

	lower, err := DataLowerBound(partID, dstInc)
	if err != nil {
		d.unpin(partID, dstInc)
		return nil, err
	}
	var prefix [DataPrefixLen]byte
	copy(prefix[:], lower)

	return &MemPartitionImporter{
		db:              d,
		groupID:         groupID,
		partID:          partID,
		dstInc:          dstInc,
		prefix:          prefix,
		rk:              rkStr,
		tinyMaxBytes:    d.tinyIngestMaxBytes,
		maxSSTFileBytes: maxIngestSSTBytes,
	}, nil
}

// Add appends one logical key/value pair in strictly ascending logical key order.
func (imp *MemPartitionImporter) Add(logicalKey, val []byte) error {
	if imp == nil {
		return fmt.Errorf("%w: nil MemPartitionImporter", ErrInvalidConfig)
	}
	imp.mu.Lock()
	defer imp.mu.Unlock()

	if imp.closed {
		return ErrClosed
	}
	if imp.hasPrev && bytes.Compare(imp.lastKey, logicalKey) >= 0 {
		return fmt.Errorf("%w: prev=%x cur=%x", ErrUnsortedKeys, imp.lastKey, logicalKey)
	}

	kCopy := make([]byte, len(logicalKey))
	copy(kCopy, logicalKey)
	vCopy := make([]byte, len(val))
	copy(vCopy, val)
	entry := Entry{Key: kCopy, Value: vCopy}

	newTotalBytes := imp.totalBytes + int64(len(logicalKey)+len(val))
	if !imp.spilled && newTotalBytes <= imp.tinyMaxBytes {
		imp.tinyEntries = append(imp.tinyEntries, entry)
	} else {
		if !imp.spilled {
			for _, e := range imp.tinyEntries {
				imp.appendSSTEntryLocked(e)
			}
			imp.tinyEntries = nil
			imp.spilled = true
		}
		imp.appendSSTEntryLocked(entry)
	}

	imp.lastKey = append(imp.lastKey[:0], logicalKey...)
	imp.hasPrev = true
	imp.entryCount++
	imp.totalBytes = newTotalBytes
	return nil
}

func (imp *MemPartitionImporter) appendSSTEntryLocked(e Entry) {
	if imp.sstFiles == 0 || imp.sstFileBytes >= imp.maxSSTFileBytes {
		imp.sstFiles++
		imp.sstFileBytes = 0
	}
	imp.sstEntries = append(imp.sstEntries, e)
	imp.sstFileBytes += int64(DataPrefixLen + len(e.Key) + len(e.Value))
}

// LastKey returns a copy of the last accepted logical key, or nil if no keys
// have been added yet.
func (imp *MemPartitionImporter) LastKey() []byte {
	if imp == nil {
		return nil
	}
	imp.mu.Lock()
	defer imp.mu.Unlock()
	if !imp.hasPrev {
		return nil
	}
	out := make([]byte, len(imp.lastKey))
	copy(out, imp.lastKey)
	return out
}

// EntryCount returns the number of entries accepted so far.
func (imp *MemPartitionImporter) EntryCount() uint64 {
	if imp == nil {
		return 0
	}
	imp.mu.Lock()
	defer imp.mu.Unlock()
	return imp.entryCount
}

// TotalBytes returns the total logical key+value bytes accepted so far.
func (imp *MemPartitionImporter) TotalBytes() int64 {
	if imp == nil {
		return 0
	}
	imp.mu.Lock()
	defer imp.mu.Unlock()
	return imp.totalBytes
}

// Incarnation returns the reserved destination incarnation for this import.
func (imp *MemPartitionImporter) Incarnation() uint64 {
	if imp == nil {
		return 0
	}
	return imp.dstInc
}

// Finish completes the import, atomically activates [0x01][groupID][partID]
// subject to opts CAS preconditions, flushes durability, and releases all
// importer resources. One-shot: safe against errors and panics.
func (imp *MemPartitionImporter) Finish(
	ctx context.Context,
	meta PartitionMeta,
	opts ImportOptions,
) (ImportStats, error) {
	if imp == nil {
		return ImportStats{}, fmt.Errorf("%w: nil MemPartitionImporter", ErrInvalidConfig)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	imp.mu.Lock()
	defer imp.mu.Unlock()

	if imp.closed {
		return ImportStats{}, ErrClosed
	}
	defer imp.releaseLocked()

	if err := ctx.Err(); err != nil {
		return ImportStats{}, err
	}

	if meta.Version == 0 {
		meta.Version = PartitionMetaVersion
	}
	if meta.State == 0 {
		meta.State = StateActive
	}
	if meta.State == StateDeleted || !meta.State.Valid() {
		return ImportStats{}, fmt.Errorf("%w: invalid import state %d", ErrInvalidMeta, meta.State)
	}

	usedFastPath := !imp.spilled
	outMeta := meta
	outMeta.Version = PartitionMetaVersion
	outMeta.Incarnation = imp.dstInc

	if !usedFastPath {
		// Mirror DB.Ingest: ingested SSTs are durable immediately before activation.
		imp.db.mu.Lock()
		if imp.db.closed {
			imp.db.mu.Unlock()
			return ImportStats{}, ErrClosed
		}
		for _, e := range imp.sstEntries {
			pk := string(EncodeDataKey(nil, imp.prefix, e.Key))
			imp.db.live[pk] = slices.Clone(e.Value)
			imp.db.durable[pk] = slices.Clone(e.Value)
		}
		imp.db.mu.Unlock()

		if hook := imp.db.onAfterIngestBeforeActivate; hook != nil {
			if err := hook(); err != nil {
				return ImportStats{}, err
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return ImportStats{}, err
	}

	var mkBuf [PartMetaKeyLen]byte
	var mvBuf [partMetaValLen]byte
	var mv []byte

	retiredOld := false
	if err := func() error {
		imp.db.incMu.Lock()
		defer imp.db.incMu.Unlock()

		imp.db.mu.RLock()
		if imp.db.closed {
			imp.db.mu.RUnlock()
			return ErrClosed
		}
		existing, found, err := imp.db.readPartMetaLocked(imp.groupID, imp.partID)
		imp.db.mu.RUnlock()
		if err != nil {
			return err
		}

		hasLive := found && existing.State != StateDeleted
		if opts.RequireAbsent && hasLive {
			return fmt.Errorf("%w: group=%d part=%d inc=%d", ErrPartitionExists, imp.groupID, imp.partID, existing.Incarnation)
		}
		if opts.ExpectedOldIncarnation != 0 {
			if !hasLive || existing.Incarnation != opts.ExpectedOldIncarnation {
				return fmt.Errorf("%w: expected old inc=%d found=%v state=%s inc=%d",
					ErrIncarnationMismatch, opts.ExpectedOldIncarnation, found, existing.State, existing.Incarnation)
			}
		}
		if hasLive && existing.OwnershipEpoch > outMeta.OwnershipEpoch {
			return fmt.Errorf("%w: existing epoch=%d > incoming epoch=%d for group=%d part=%d",
				ErrStaleEpoch, existing.OwnershipEpoch, outMeta.OwnershipEpoch, imp.groupID, imp.partID)
		}
		if found && existing.ReclaimedBelowEpoch > outMeta.ReclaimedBelowEpoch {
			outMeta.ReclaimedBelowEpoch = existing.ReclaimedBelowEpoch
		}
		mv, err = EncodePartMeta(&mvBuf, outMeta)
		if err != nil {
			return err
		}

		var oldInc uint64
		var oldRK []byte
		var oldRKBuf [ReclaimKeyLen]byte
		var oldRVBuf [reclaimValLen]byte
		if hasLive && existing.Incarnation != imp.dstInc {
			oldInc = existing.Incarnation
			oldRK, err = EncodeReclaimKey(&oldRKBuf, imp.partID, oldInc)
			if err != nil {
				return err
			}
			retiredOld = true
		}

		var transitioned *memPartitionIncState
		if retiredOld {
			transitioned = imp.db.hideIncStateLocked(imp.partID, oldInc)
		}
		applied := false
		defer func() {
			if !applied {
				restoreMemHiddenIncStateLocked(transitioned)
			}
		}()

		imp.db.mu.Lock()
		if imp.db.closed {
			imp.db.mu.Unlock()
			return ErrClosed
		}
		if usedFastPath {
			for _, e := range imp.tinyEntries {
				pk := string(EncodeDataKey(nil, imp.prefix, e.Key))
				imp.db.live[pk] = slices.Clone(e.Value)
			}
		}
		if retiredOld {
			imp.db.live[string(oldRK)] = slices.Clone(encodeReclaimVal(&oldRVBuf, ReclaimReasonRetired, imp.db.clock.Now().UnixNano()))
		}
		delete(imp.db.live, imp.rk)
		imp.db.live[string(EncodePartMetaKey(&mkBuf, imp.groupID, imp.partID))] = slices.Clone(mv)
		actSeq := imp.db.writeSeq.Add(1)
		imp.db.mu.Unlock()
		imp.db.createdWriteSeq[incKey{partID: imp.partID, inc: imp.dstInc}] = actSeq
		applied = true
		return nil
	}(); err != nil {
		return ImportStats{}, err
	}

	if !retiredOld {
		imp.db.pendingReclaims.Add(-1)
	}
	st := ImportStats{
		Committed:         true,
		Incarnation:       imp.dstInc,
		Keys:              imp.entryCount,
		Bytes:             uint64(imp.totalBytes),
		UsedBatchFastPath: usedFastPath,
	}
	if !usedFastPath {
		st.SSTFiles = imp.sstFiles
		st.IngestBytes = uint64(imp.totalBytes)
	}
	if err := imp.db.FlushContext(context.WithoutCancel(ctx)); err != nil {
		return st, err
	}

	return st, nil
}

// Abort cancels an in-progress MemPartitionImporter and releases its staging
// incarnation pin. Idempotent: safe to call multiple times or after Finish.
func (imp *MemPartitionImporter) Abort() error {
	if imp == nil {
		return nil
	}
	imp.mu.Lock()
	defer imp.mu.Unlock()
	imp.releaseLocked()
	return nil
}

func (imp *MemPartitionImporter) releaseLocked() {
	if imp.closed {
		return
	}
	imp.closed = true
	imp.tinyEntries = nil
	imp.sstEntries = nil
	if imp.db != nil {
		imp.db.unpin(imp.partID, imp.dstInc)
	}
}

// ImportMemPartitionWithOptions mirrors ImportPartitionWithOptions on MemDB.
func ImportMemPartitionWithOptions(
	ctx context.Context,
	db *MemDB,
	groupID uint32,
	partID partition.PartitionID,
	meta PartitionMeta,
	iter EntryIterator,
	opts ImportOptions,
) (ImportStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if db == nil {
		return ImportStats{}, fmt.Errorf("%w: nil MemDB", ErrInvalidConfig)
	}
	if !partID.Valid() {
		return ImportStats{}, partition.ErrInvalidPartitionID
	}
	if err := ctx.Err(); err != nil {
		return ImportStats{}, err
	}

	if meta.Version == 0 {
		meta.Version = PartitionMetaVersion
	}
	if meta.State == 0 {
		meta.State = StateActive
	}
	if meta.State == StateDeleted || !meta.State.Valid() {
		return ImportStats{}, fmt.Errorf("%w: invalid import state %d", ErrInvalidMeta, meta.State)
	}

	imp, err := db.NewMemPartitionImporter(ctx, groupID, partID)
	if err != nil {
		return ImportStats{}, err
	}
	defer func() { _ = imp.Abort() }()

	if iter != nil {
		for iter.Next() {
			if err := ctx.Err(); err != nil {
				return ImportStats{}, err
			}
			if err := imp.Add(iter.Key(), iter.Value()); err != nil {
				return ImportStats{}, err
			}
		}
		if err := iter.Err(); err != nil {
			return ImportStats{}, err
		}
	}

	return imp.Finish(ctx, meta, opts)
}

// RunReclaimOnce physically removes unpinned, inactive incarnations in MemDB.
func (d *MemDB) RunReclaimOnce(ctx context.Context, compact bool) (ReclaimStats, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return ReclaimStats{}, err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return ReclaimStats{}, ErrClosed
	}

	activeSet := make(map[incKey]struct{})
	var candidates []incKey
	for k, v := range d.live {
		kb := []byte(k)
		if len(kb) == 0 {
			continue
		}
		switch kb[0] {
		case nsPartMeta:
			m, err := DecodePartMeta(v)
			if err != nil {
				return ReclaimStats{}, err
			}
			if m.State != StateDeleted {
				_, pid, err := DecodePartMetaKey(kb)
				if err != nil {
					return ReclaimStats{}, err
				}
				activeSet[incKey{partID: pid, inc: m.Incarnation}] = struct{}{}
			}
		case nsReclaim:
			pid, inc, err := DecodeReclaimKey(kb)
			if err != nil {
				return ReclaimStats{}, err
			}
			candidates = append(candidates, incKey{partID: pid, inc: inc})
		}
	}

	var stats ReclaimStats
	for _, cand := range candidates {
		stats.Scanned++
		if _, active := activeSet[cand]; active {
			stats.SkippedActive++
			continue
		}
		if d.incPins[cand] > 0 {
			stats.SkippedPinned++
			continue
		}

		start := d.clock.MonoNow()
		lower, err := DataLowerBound(cand.partID, cand.inc)
		if err != nil {
			return stats, err
		}
		upper, err := DataUpperBound(cand.partID, cand.inc)
		if err != nil {
			return stats, err
		}
		for k := range d.live {
			kb := []byte(k)
			if bytes.Compare(kb, lower) >= 0 && bytes.Compare(kb, upper) < 0 {
				delete(d.live, k)
			}
		}
		var rkBuf [ReclaimKeyLen]byte
		rk, err := EncodeReclaimKey(&rkBuf, cand.partID, cand.inc)
		if err != nil {
			return stats, err
		}
		delete(d.live, string(rk))
		d.writeSeq.Add(1)
		d.durable = cloneKVMap(d.live)
		advanceAtomicMax(&d.flushedSeq, d.writeSeq.Load())

		durNS := int64(d.clock.MonoNow() - start)
		d.physicalReclaims.Add(1)
		d.lastPhysicalReclaimNS.Store(durNS)
		d.pendingReclaims.Add(-1)
		stats.Reclaimed++
		if compact {
			stats.Compacted++
		}
	}
	return stats, nil
}

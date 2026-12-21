// Package kvpool adapts a pebblepool PartitionHandle (or MemPartitionHandle) to
// all kvstore/engine storage interfaces for multi-partition KV groups.
package kvpool

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
)

// groupGateKey identifies a replication group's [0x00][groupID] watermark
// within one backing pool DB (*pebblepool.DB or *pebblepool.MemDB).
type groupGateKey struct {
	db      any
	groupID uint32
}

// groupGate serializes [0x00][groupID] read-check-write updates across sibling
// partitions belonging to the same (db, groupID) so concurrent per-partition
// Apply / ApplyControlMeta calls can never regress the group watermark.
type groupGate struct {
	key  groupGateKey
	mu   sync.Mutex
	refs int64
}

var (
	groupGatesMu sync.Mutex
	groupGates   = make(map[groupGateKey]*groupGate)
)

func acquireGroupGate(db any, groupID uint32) *groupGate {
	k := groupGateKey{db: db, groupID: groupID}
	groupGatesMu.Lock()
	g := groupGates[k]
	if g == nil {
		g = &groupGate{key: k}
		groupGates[k] = g
	}
	g.refs++
	groupGatesMu.Unlock()
	return g
}

func releaseGroupGate(g *groupGate) {
	if g == nil {
		return
	}
	groupGatesMu.Lock()
	g.refs--
	if g.refs <= 0 {
		delete(groupGates, g.key)
	}
	groupGatesMu.Unlock()
}

// Engine implements all kvstore/engine storage interfaces over a single
// pebblepool partition handle (*pebblepool.PartitionHandle or
// *pebblepool.MemPartitionHandle).
//
// Lock hierarchy (strict DAG, never invert):
//
//	Engine.applyMu -> groupGate.mu -> pebblepool handle/DB locks
//	Engine.applyMu -> Engine.closeMu (leaf)
//	groupGatesMu (strict leaf, held only for map refcount in newEngine/Close)
//	kvpoolListSnapshot.mu / kvpoolRangeSnapshot.mu -> pebblepool snapshot locks
type Engine struct {
	backend   partitionBackend
	groupGate *groupGate

	// applyMu serializes Apply, ApplyWithPartitionSeq, ApplyControlMeta,
	// HideAndScheduleReclaim, and Close handle teardown, and guards the
	// reusable encode scratch buffers.
	applyMu  sync.Mutex
	keyBuf   [maxPhysKeyLen]byte
	keyBuf2  [maxPhysKeyLen]byte
	metaBuf  [metaLen]byte
	idValBuf [listIDValLen]byte

	appliedGroupLSN atomic.Uint64
	appliedPartSeq  atomic.Uint64
	flushedGroupLSN atomic.Uint64

	// valueReads counts how many times Get/GetWithMaxBytes or ScanRange read a
	// suffixValue record from the underlying backend.
	valueReads atomic.Int64

	// Lock-free in-flight read/snapshot/export/flush tracking against Close.
	// Bit 63 (engClosingBit) is set once by Close(); bits 0..62 count active ops.
	opState    atomic.Uint64
	opsDrained chan struct{}

	// closeMu serializes Close() initiation and closeDone/closeErr publication.
	closeMu     sync.Mutex
	isClosed    bool
	closeDone   chan struct{}
	closeErr    error
	closeCtx    context.Context
	closeCancel context.CancelFunc
}

const (
	engClosingBit uint64 = 1 << 63
	engCountMask  uint64 = engClosingBit - 1
)

var (
	_ kvengine.Engine                  = (*Engine)(nil)
	_ kvengine.PartitionSeqEngine      = (*Engine)(nil)
	_ kvengine.ListMetaScanner         = (*Engine)(nil)
	_ kvengine.ListSnapshotter         = (*Engine)(nil)
	_ kvengine.RangeSnapshotter        = (*Engine)(nil)
	_ kvengine.ValueGetterWithMaxBytes = (*Engine)(nil)
)

// New returns an Engine backed by a Pebble-based pebblepool.PartitionHandle.
func New(handle *pebblepool.PartitionHandle) (*Engine, error) {
	if handle == nil || handle.DB() == nil {
		return nil, fmt.Errorf("statestore/kvpool: nil partition handle: %w", pebblepool.ErrInvalidConfig)
	}
	if handle.DB().Class() != pebblepool.ClassKV {
		return nil, fmt.Errorf("statestore/kvpool: expected ClassKV pool, got %s: %w", handle.DB().Class(), pebblepool.ErrInvalidConfig)
	}
	return newEngine(&pebbleBackend{h: handle})
}

// NewMem returns an Engine backed by an in-memory pebblepool.MemPartitionHandle.
func NewMem(handle *pebblepool.MemPartitionHandle) (*Engine, error) {
	if handle == nil || handle.DB() == nil {
		return nil, fmt.Errorf("statestore/kvpool: nil mem partition handle: %w", pebblepool.ErrInvalidConfig)
	}
	if handle.DB().Class() != pebblepool.ClassKV {
		return nil, fmt.Errorf("statestore/kvpool: expected ClassKV mempool, got %s: %w", handle.DB().Class(), pebblepool.ErrInvalidConfig)
	}
	return newEngine(&memBackend{h: handle})
}

func newEngine(b partitionBackend) (*Engine, error) {
	meta := b.Meta()
	if meta.State == pebblepool.StateDeleted {
		return nil, pebblepool.ErrPartitionDeleted
	}
	closeCtx, closeCancel := context.WithCancel(context.Background())
	e := &Engine{
		backend:     b,
		groupGate:   acquireGroupGate(b.DBKey(), b.GroupID()),
		opsDrained:  make(chan struct{}),
		closeDone:   make(chan struct{}),
		closeCtx:    closeCtx,
		closeCancel: closeCancel,
	}
	e.appliedPartSeq.Store(meta.AppliedPartitionSeq)
	e.appliedGroupLSN.Store(meta.AppliedGroupLSN)
	return e, nil
}

func (e *Engine) closed() bool {
	return e.opState.Load()&engClosingBit != 0
}

func (e *Engine) acquireSnap() error {
	for {
		cur := e.opState.Load()
		if cur&engClosingBit != 0 {
			return pebblepool.ErrClosed
		}
		if e.opState.CompareAndSwap(cur, cur+1) {
			return nil
		}
	}
}

func (e *Engine) releaseSnap() {
	if e.opState.Add(^uint64(0)) == engClosingBit {
		close(e.opsDrained)
	}
}

// GroupID returns the replication group ID bound to this partition handle.
func (e *Engine) GroupID() uint32 { return e.backend.GroupID() }

// PartitionID returns the logical partition ID bound to this partition handle.
func (e *Engine) PartitionID() partition.PartitionID { return e.backend.PartitionID() }

// Incarnation returns the immutable physical incarnation of this partition handle.
func (e *Engine) Incarnation() uint64 { return e.backend.Incarnation() }

// Meta returns the partition handle's latest committed PartitionMeta.
func (e *Engine) Meta() pebblepool.PartitionMeta { return e.backend.Meta() }

// ValueReads returns the number of suffixValue reads performed on the backend.
func (e *Engine) ValueReads() int64 { return e.valueReads.Load() }

// BackgroundError returns the most recent active Pebble background error, or nil.
func (e *Engine) BackgroundError() error { return e.backend.BackgroundError() }

// HealthStats returns Pebble background error and write-stall counters for the
// backing pool DB.
func (e *Engine) HealthStats() pebblepool.HealthStats { return e.backend.HealthStats() }

// CompactionStats returns Pebble LSM compaction metrics for the backing pool DB.
func (e *Engine) CompactionStats() pebblepool.CompactionStats { return e.backend.CompactionStats() }

// AppliedLSN returns the physical AppliedGroupLSN of the last completed Apply.
func (e *Engine) AppliedLSN() uint64 {
	return e.appliedGroupLSN.Load()
}

// AppliedPartitionSeq returns the partition-local logical PartitionSeq of the
// last completed ApplyWithPartitionSeq (or imported/control metadata).
func (e *Engine) AppliedPartitionSeq() partition.PartitionSeq {
	return partition.PartitionSeq(e.appliedPartSeq.Load())
}

// Apply atomically writes muts and advances AppliedGroupLSN to groupLSN in one
// batch, updating both [0x01][groupID][partID] and [0x00][groupID].
func (e *Engine) Apply(muts []kvengine.Mutation, groupLSN uint64) error {
	return e.apply(muts, groupLSN, 0, false)
}

// ApplyWithPartitionSeq atomically writes muts, advances AppliedGroupLSN to
// groupLSN, and updates AppliedPartitionSeq to partSeq in one batch, updating
// both [0x01][groupID][partID] and [0x00][groupID].
//
// For len(muts) > 0, partSeq must be valid and strictly greater than the
// current AppliedPartitionSeq. For len(muts) == 0 (control-record catch-up),
// partSeq must not regress below the current AppliedPartitionSeq.
func (e *Engine) ApplyWithPartitionSeq(muts []kvengine.Mutation, groupLSN uint64, partSeq partition.PartitionSeq) error {
	return e.apply(muts, groupLSN, partSeq, true)
}

func (e *Engine) apply(muts []kvengine.Mutation, groupLSN uint64, partSeq partition.PartitionSeq, withPartSeq bool) error {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()

	if e.closed() {
		return pebblepool.ErrClosed
	}

	curLSN := e.appliedGroupLSN.Load()
	if groupLSN <= curLSN {
		return fmt.Errorf("statestore/kvpool: apply of LSN %d at applied LSN %d", groupLSN, curLSN)
	}

	curPartSeq := partition.PartitionSeq(e.appliedPartSeq.Load())
	newPartSeq := curPartSeq
	advancePartSeq := withPartSeq
	if withPartSeq {
		if len(muts) > 0 {
			if !partSeq.Valid() {
				return fmt.Errorf("statestore/kvpool: apply at LSN %d with invalid PartitionSeq: %w", groupLSN, partition.ErrInvalidPartitionSeq)
			}
			if partSeq <= curPartSeq {
				return fmt.Errorf("statestore/kvpool: apply of PartitionSeq %d at or below applied PartitionSeq %d: %w", partSeq, curPartSeq, partition.ErrNonMonotonicSeq)
			}
			newPartSeq = partSeq
		} else {
			if partSeq < curPartSeq {
				return fmt.Errorf("statestore/kvpool: apply of PartitionSeq %d below applied PartitionSeq %d: %w", partSeq, curPartSeq, partition.ErrNonMonotonicSeq)
			}
			newPartSeq = partSeq
		}
	} else if len(muts) > 0 {
		// Legacy 2-arg Apply fallback: monotonically advance AppliedPartitionSeq
		// (>= curPartSeq+1 and >= groupLSN) so data mutations are never persisted
		// with AppliedPartitionSeq == 0.
		if uint64(curPartSeq) == math.MaxUint64 {
			return fmt.Errorf("statestore/kvpool: apply at LSN %d overflows PartitionSeq: %w", groupLSN, partition.ErrPartitionSeqOverflow)
		}
		nextSeq := curPartSeq + 1
		if glSeq := partition.PartitionSeq(groupLSN); glSeq > nextSeq {
			nextSeq = glSeq
		}
		newPartSeq = nextSeq
		advancePartSeq = true
	}

	meta := e.backend.Meta()
	if meta.State == pebblepool.StateDeleted {
		return pebblepool.ErrPartitionDeleted
	}
	if meta.State == pebblepool.StateFrozen {
		return pebblepool.ErrPartitionFrozen
	}
	meta.AppliedGroupLSN = groupLSN
	if advancePartSeq {
		meta.AppliedPartitionSeq = uint64(newPartSeq)
	}

	var writeFn func(w batchWriter) error
	if len(muts) > 0 {
		writeFn = func(w batchWriter) error {
			return e.encodeMutations(w, muts)
		}
	}

	if err := e.applyWithGroupGuard(writeFn, meta, groupLSN, false); err != nil {
		return err
	}

	// Store appliedPartSeq before appliedGroupLSN so concurrent readers never
	// observe a newer AppliedLSN paired with an older AppliedPartitionSeq.
	if advancePartSeq {
		e.appliedPartSeq.Store(uint64(newPartSeq))
	}
	e.appliedGroupLSN.Store(groupLSN)
	return nil
}

// applyWithGroupGuard serializes [0x00][groupID] updates across sibling
// partitions sharing (db, groupID) using the backing DB's in-memory cached
// group LSN (zero per-write Pebble reads) so [0x00][groupID] is strictly
// monotonically non-decreasing. Caller holds e.applyMu.
func (e *Engine) applyWithGroupGuard(writeFn func(w batchWriter) error, meta pebblepool.PartitionMeta, groupLSN uint64, isControl bool) error {
	e.groupGate.mu.Lock()
	defer e.groupGate.mu.Unlock()

	writeGroupLSN := groupLSN
	if writeGroupLSN > 0 {
		curGroupLSN, err := e.backend.CachedGroupAppliedLSN()
		if err != nil {
			return err
		}
		if curGroupLSN >= writeGroupLSN {
			writeGroupLSN = 0
		}
	}
	if isControl {
		return e.backend.ApplyControlMeta(meta, writeGroupLSN)
	}
	return e.backend.Apply(writeFn, meta, writeGroupLSN)
}

// GroupBatchItem describes one partition's mutations and target watermarks to
// apply atomically inside ApplyGroupBatch.
type GroupBatchItem struct {
	Engine   *Engine
	Muts     []kvengine.Mutation
	GroupLSN uint64
	PartSeq  partition.PartitionSeq
}

// ApplyGroupBatch atomically writes mutations and advances per-partition
// AppliedGroupLSN / AppliedPartitionSeq and [0x00][groupID] AppliedGroupLSN
// across multiple sibling Engines sharing the same backing pool DB and groupID
// in ONE atomic Pebble (or MemDB) batch.
//
// Engine.applyMu locks are acquired in strictly ascending PartitionID order
// before acquiring groupGate.mu once, preserving the global lock DAG with zero
// AB-BA deadlock risk. Any validation or storage error aborts the entire batch
// leaving every engine's data and in-memory watermarks unchanged.
func ApplyGroupBatch(groupID uint32, groupAppliedLSN uint64, items []GroupBatchItem) error {
	if len(items) == 0 {
		return nil
	}
	if len(items) == 1 {
		item := &items[0]
		if item.Engine == nil || item.Engine.GroupID() != groupID {
			return fmt.Errorf("statestore/kvpool: invalid engine in group batch for group %d: %w", groupID, pebblepool.ErrInvalidGroupBatch)
		}
		if groupAppliedLSN <= item.GroupLSN {
			return item.Engine.ApplyWithPartitionSeq(item.Muts, item.GroupLSN, item.PartSeq)
		}
	}

	var orderBuf [16]int
	var order []int
	if len(items) <= len(orderBuf) {
		order = orderBuf[:len(items)]
	} else {
		order = make([]int, len(items))
	}

	firstEng := items[0].Engine
	if firstEng == nil {
		return fmt.Errorf("statestore/kvpool: nil engine in group batch: %w", pebblepool.ErrInvalidGroupBatch)
	}
	firstDBKey := firstEng.backend.DBKey()
	firstGate := firstEng.groupGate
	var (
		pebbleDB *pebblepool.DB
		memDB    *pebblepool.MemDB
	)
	switch b := firstEng.backend.(type) {
	case *pebbleBackend:
		pebbleDB = b.h.DB()
	case *memBackend:
		memDB = b.h.DB()
	default:
		return fmt.Errorf("statestore/kvpool: unsupported backend %T in group batch: %w", firstEng.backend, pebblepool.ErrInvalidGroupBatch)
	}

	for i := range items {
		e := items[i].Engine
		if e == nil || e.GroupID() != groupID || e.backend.DBKey() != firstDBKey || e.groupGate != firstGate {
			return fmt.Errorf("statestore/kvpool: engine mismatch in group batch for group %d: %w", groupID, pebblepool.ErrInvalidGroupBatch)
		}
		if pebbleDB != nil {
			if _, ok := e.backend.(*pebbleBackend); !ok {
				return fmt.Errorf("statestore/kvpool: mixed backend in group batch for group %d: %w", groupID, pebblepool.ErrInvalidGroupBatch)
			}
		} else {
			if _, ok := e.backend.(*memBackend); !ok {
				return fmt.Errorf("statestore/kvpool: mixed backend in group batch for group %d: %w", groupID, pebblepool.ErrInvalidGroupBatch)
			}
		}
		order[i] = i
	}

	// Sort indices ascending by PartitionID so Engine.applyMu is always acquired
	// in strict canonical ascending PartitionID order.
	for i := 1; i < len(order); i++ {
		idx := order[i]
		pid := items[idx].Engine.PartitionID()
		j := i - 1
		for j >= 0 && items[order[j]].Engine.PartitionID() > pid {
			order[j+1] = order[j]
			j--
		}
		order[j+1] = idx
	}
	for i := 1; i < len(order); i++ {
		if items[order[i-1]].Engine.PartitionID() == items[order[i]].Engine.PartitionID() {
			return fmt.Errorf("statestore/kvpool: duplicate partition %d in group batch: %w", items[order[i]].Engine.PartitionID(), pebblepool.ErrInvalidGroupBatch)
		}
	}

	locked := 0
	defer func() {
		for i := locked - 1; i >= 0; i-- {
			items[order[i]].Engine.applyMu.Unlock()
		}
	}()
	for _, idx := range order {
		items[idx].Engine.applyMu.Lock()
		locked++
	}

	firstGate.mu.Lock()
	defer firstGate.mu.Unlock()

	var metasBuf [16]pebblepool.PartitionMeta
	var metas []pebblepool.PartitionMeta
	if len(order) <= len(metasBuf) {
		metas = metasBuf[:len(order)]
	} else {
		metas = make([]pebblepool.PartitionMeta, len(order))
	}

	effectiveGroupLSN := groupAppliedLSN
	for k, idx := range order {
		item := &items[idx]
		e := item.Engine
		if e.closed() {
			return pebblepool.ErrClosed
		}
		curLSN := e.appliedGroupLSN.Load()
		if item.GroupLSN <= curLSN {
			return fmt.Errorf("statestore/kvpool: apply of LSN %d at applied LSN %d", item.GroupLSN, curLSN)
		}
		curPartSeq := partition.PartitionSeq(e.appliedPartSeq.Load())
		if len(item.Muts) > 0 {
			if !item.PartSeq.Valid() {
				return fmt.Errorf("statestore/kvpool: apply at LSN %d with invalid PartitionSeq: %w", item.GroupLSN, partition.ErrInvalidPartitionSeq)
			}
			if item.PartSeq <= curPartSeq {
				return fmt.Errorf("statestore/kvpool: apply of PartitionSeq %d at or below applied PartitionSeq %d: %w", item.PartSeq, curPartSeq, partition.ErrNonMonotonicSeq)
			}
		} else {
			if item.PartSeq < curPartSeq {
				return fmt.Errorf("statestore/kvpool: apply of PartitionSeq %d below applied PartitionSeq %d: %w", item.PartSeq, curPartSeq, partition.ErrNonMonotonicSeq)
			}
		}

		meta := e.backend.Meta()
		if meta.State == pebblepool.StateDeleted {
			return pebblepool.ErrPartitionDeleted
		}
		if meta.State == pebblepool.StateFrozen {
			return pebblepool.ErrPartitionFrozen
		}
		meta.AppliedGroupLSN = item.GroupLSN
		meta.AppliedPartitionSeq = uint64(item.PartSeq)
		metas[k] = meta
		if item.GroupLSN > effectiveGroupLSN {
			effectiveGroupLSN = item.GroupLSN
		}
	}

	writeGroupLSN := effectiveGroupLSN
	if writeGroupLSN > 0 {
		curGroupLSN, err := firstEng.backend.CachedGroupAppliedLSN()
		if err != nil {
			return err
		}
		if curGroupLSN >= writeGroupLSN {
			writeGroupLSN = 0
		}
	}

	if pebbleDB != nil {
		var opsBuf [16]pebblepool.GroupPartitionApply
		var ops []pebblepool.GroupPartitionApply
		if len(order) <= len(opsBuf) {
			ops = opsBuf[:len(order)]
		} else {
			ops = make([]pebblepool.GroupPartitionApply, len(order))
		}
		for k, idx := range order {
			item := &items[idx]
			e := item.Engine
			pb := e.backend.(*pebbleBackend)
			var fn func(w *pebblepool.PartitionWriter) error
			if len(item.Muts) > 0 {
				muts := item.Muts
				fn = func(w *pebblepool.PartitionWriter) error {
					return e.encodeMutations(w, muts)
				}
			}
			ops[k] = pebblepool.GroupPartitionApply{
				Handle: pb.h,
				Fn:     fn,
				Meta:   metas[k],
			}
		}
		if err := pebbleDB.ApplyGroupOps(groupID, writeGroupLSN, ops); err != nil {
			return err
		}
	} else {
		var opsBuf [16]pebblepool.MemGroupPartitionApply
		var ops []pebblepool.MemGroupPartitionApply
		if len(order) <= len(opsBuf) {
			ops = opsBuf[:len(order)]
		} else {
			ops = make([]pebblepool.MemGroupPartitionApply, len(order))
		}
		for k, idx := range order {
			item := &items[idx]
			e := item.Engine
			mb := e.backend.(*memBackend)
			var fn func(w *pebblepool.MemPartitionWriter) error
			if len(item.Muts) > 0 {
				muts := item.Muts
				fn = func(w *pebblepool.MemPartitionWriter) error {
					return e.encodeMutations(w, muts)
				}
			}
			ops[k] = pebblepool.MemGroupPartitionApply{
				Handle: mb.h,
				Fn:     fn,
				Meta:   metas[k],
			}
		}
		if err := memDB.ApplyGroupOps(groupID, writeGroupLSN, ops); err != nil {
			return err
		}
	}

	// Store appliedPartSeq before appliedGroupLSN on every engine so concurrent
	// readers never observe a newer AppliedLSN paired with an older PartitionSeq.
	for _, idx := range order {
		item := &items[idx]
		e := item.Engine
		e.appliedPartSeq.Store(uint64(item.PartSeq))
		e.appliedGroupLSN.Store(item.GroupLSN)
	}
	return nil
}

func (e *Engine) encodeMutations(w batchWriter, muts []kvengine.Mutation) error {
	for i := range muts {
		m := &muts[i]
		switch m.Op {
		case kvengine.OpPut:
			n := encodeKeyPrefix(e.keyBuf[:], m.Key)
			key := e.keyBuf[:n+1]
			key[n] = suffixMeta
			encodeMeta(&e.metaBuf, m.Meta)
			if err := w.Set(key, e.metaBuf[:]); err != nil {
				return err
			}
			key[n] = suffixValue
			if err := w.Set(key, m.Value); err != nil {
				return err
			}
		case kvengine.OpSetMeta:
			n := encodeKeyPrefix(e.keyBuf[:], m.Key)
			key := e.keyBuf[:n+1]
			key[n] = suffixMeta
			encodeMeta(&e.metaBuf, m.Meta)
			if err := w.Set(key, e.metaBuf[:]); err != nil {
				return err
			}
		case kvengine.OpDelete:
			n := encodeKeyPrefix(e.keyBuf[:], m.Key)
			key := e.keyBuf[:n+1]
			key[n] = suffixMeta
			if err := w.Delete(key); err != nil {
				return err
			}
			key[n] = suffixValue
			if err := w.Delete(key); err != nil {
				return err
			}
		case kvengine.OpPutListItem:
			if m.Key.Kind != kvstore.KindList || m.ItemSeq == 0 {
				return fmt.Errorf("statestore/kvpool: invalid list item put")
			}
			itemKey := encodeListItemKey(&e.keyBuf, m.Key, m.ItemSeq, m.ItemIDBytes())
			if err := w.Set(itemKey, m.Value); err != nil {
				return err
			}
			if m.ItemIDLen > 0 {
				idKey := encodeListIDKey(&e.keyBuf, m.Key, m.ItemIDBytes())
				encodeListIDValue(&e.idValBuf, m.ItemSeq, uint32(len(m.Value)))
				if err := w.Set(idKey, e.idValBuf[:]); err != nil {
					return err
				}
			}
		case kvengine.OpDeleteListItem:
			if m.Key.Kind != kvstore.KindList || m.ItemSeq == 0 {
				return fmt.Errorf("statestore/kvpool: invalid list item delete")
			}
			itemKey := encodeListItemKey(&e.keyBuf, m.Key, m.ItemSeq, m.ItemIDBytes())
			if err := w.Delete(itemKey); err != nil {
				return err
			}
			if m.ItemIDLen > 0 {
				idKey := encodeListIDKey(&e.keyBuf, m.Key, m.ItemIDBytes())
				if err := w.Delete(idKey); err != nil {
					return err
				}
			}
		case kvengine.OpDeleteListItems:
			if m.Key.Kind != kvstore.KindList {
				return fmt.Errorf("statestore/kvpool: invalid list items delete")
			}
			start, end := encodeListItemsRange(&e.keyBuf, &e.keyBuf2, m.Key)
			if err := w.DeleteRange(start, end); err != nil {
				return err
			}
		default:
			return fmt.Errorf("statestore/kvpool: unknown op %d", m.Op)
		}
	}
	return nil
}

// ApplyControlMeta atomically persists partition control transitions (such as
// StateFrozen, FrozenAtSeq, FrozenEpoch, OwnershipEpoch, AppliedPartitionSeq)
// alongside [0x00][groupID] AppliedGroupLSN (when groupLSN > 0) in ONE batch.
//
// Zero-valued Version, State, Incarnation, OwnershipEpoch, AppliedGroupLSN, and
// AppliedPartitionSeq inherit the handle's current values so callers cannot
// accidentally regress watermarks or clear ownership metadata.
func (e *Engine) ApplyControlMeta(meta pebblepool.PartitionMeta, groupLSN uint64) error {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()

	if e.closed() {
		return pebblepool.ErrClosed
	}

	curMeta := e.backend.Meta()
	if curMeta.State == pebblepool.StateDeleted {
		return pebblepool.ErrPartitionDeleted
	}

	curLSN := e.appliedGroupLSN.Load()
	curPartSeq := e.appliedPartSeq.Load()

	if meta.Version == 0 {
		meta.Version = pebblepool.PartitionMetaVersion
	}
	if meta.State == 0 {
		meta.State = curMeta.State
	}
	if meta.Incarnation == 0 {
		meta.Incarnation = curMeta.Incarnation
	}
	if meta.OwnershipEpoch == 0 {
		meta.OwnershipEpoch = curMeta.OwnershipEpoch
	} else if meta.OwnershipEpoch < curMeta.OwnershipEpoch {
		return fmt.Errorf("statestore/kvpool: control meta OwnershipEpoch %d below current %d: %w (%w)", meta.OwnershipEpoch, curMeta.OwnershipEpoch, pebblepool.ErrStaleEpoch, pebblepool.ErrInvalidMeta)
	}
	if meta.State == pebblepool.StateFrozen && curMeta.State == pebblepool.StateFrozen {
		if meta.FrozenAtSeq == 0 {
			meta.FrozenAtSeq = curMeta.FrozenAtSeq
		}
		if meta.FrozenEpoch == 0 {
			meta.FrozenEpoch = curMeta.FrozenEpoch
		}
	}

	if groupLSN > 0 {
		if meta.AppliedGroupLSN == 0 {
			meta.AppliedGroupLSN = groupLSN
		} else if meta.AppliedGroupLSN != groupLSN {
			return fmt.Errorf("statestore/kvpool: control meta AppliedGroupLSN %d != groupLSN %d: %w", meta.AppliedGroupLSN, groupLSN, pebblepool.ErrInvalidMeta)
		}
		if groupLSN < curLSN {
			return fmt.Errorf("statestore/kvpool: control meta LSN %d below applied LSN %d: %w", groupLSN, curLSN, pebblepool.ErrInvalidMeta)
		}
	} else {
		if meta.AppliedGroupLSN != 0 && meta.AppliedGroupLSN != curLSN {
			return fmt.Errorf("statestore/kvpool: control meta AppliedGroupLSN %d cannot advance when groupLSN == 0 (current %d): %w", meta.AppliedGroupLSN, curLSN, pebblepool.ErrInvalidMeta)
		}
		meta.AppliedGroupLSN = curLSN
	}

	if meta.AppliedPartitionSeq == 0 {
		meta.AppliedPartitionSeq = curPartSeq
	} else if meta.AppliedPartitionSeq < curPartSeq {
		return fmt.Errorf("statestore/kvpool: control meta PartitionSeq %d below applied PartitionSeq %d: %w", meta.AppliedPartitionSeq, curPartSeq, partition.ErrNonMonotonicSeq)
	}

	if err := e.applyWithGroupGuard(nil, meta, groupLSN, true); err != nil {
		return err
	}

	e.appliedPartSeq.Store(meta.AppliedPartitionSeq)
	e.appliedGroupLSN.Store(meta.AppliedGroupLSN)
	return nil
}

// Flush flushes the backing pool DB memtable and returns the durable flushed
// AppliedGroupLSN for this partition.
func (e *Engine) Flush() (uint64, error) {
	return e.FlushContext(context.Background())
}

// FlushContext flushes the backing pool DB memtable while respecting ctx
// cancellation (and Engine.Close()) and returns the durable flushed
// AppliedGroupLSN for this partition.
func (e *Engine) FlushContext(ctx context.Context) (uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return e.flushedGroupLSN.Load(), err
	}
	if err := e.acquireSnap(); err != nil {
		return e.flushedGroupLSN.Load(), err
	}
	defer e.releaseSnap()

	// Derive a context cancelled when either caller ctx or Engine.Close() fires
	// so Engine.Close() never blocks indefinitely on a stalled DB flush.
	flushCtx, cancel := context.WithCancel(ctx)
	stopCloseWatch := context.AfterFunc(e.closeCtx, cancel)
	defer func() {
		stopCloseWatch()
		cancel()
	}()

	// Snapshot appliedGroupLSN BEFORE FlushContext so every batch up to lsn
	// has already incremented DB.writeSeq before DB.FlushContext reads it.
	lsn := e.appliedGroupLSN.Load()
	if err := e.backend.FlushContext(flushCtx); err != nil {
		if e.closeCtx.Err() != nil && ctx.Err() == nil {
			return e.flushedGroupLSN.Load(), pebblepool.ErrClosed
		}
		return e.flushedGroupLSN.Load(), err
	}
	return e.advanceFlushedGroupLSN(lsn), nil
}

func (e *Engine) advanceFlushedGroupLSN(target uint64) uint64 {
	for {
		cur := e.flushedGroupLSN.Load()
		if target <= cur {
			return cur
		}
		if e.flushedGroupLSN.CompareAndSwap(cur, target) {
			return target
		}
	}
}

// ExportSnapshot streams a consistent snapshot cut of this partition's logical
// keys and values in strictly ascending key order, returning the exact
// PartitionMeta read from the same snapshot cut.
func (e *Engine) ExportSnapshot(ctx context.Context, emit func(key, val []byte) error) (pebblepool.PartitionMeta, error) {
	if err := e.acquireSnap(); err != nil {
		return pebblepool.PartitionMeta{}, err
	}
	defer e.releaseSnap()
	return e.backend.ExportSnapshot(ctx, emit)
}

// HideAndScheduleReclaim logically deletes/hides this partition and schedules
// asynchronous physical reclamation of its incarnation once open snapshots
// close.
func (e *Engine) HideAndScheduleReclaim(ctx context.Context) error {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()

	if e.closed() {
		return pebblepool.ErrClosed
	}
	return e.backend.HideAndScheduleReclaim(ctx)
}

// Close cancels in-flight flushes, drains all active snapshots, iterators,
// reads, and exports, then closes the underlying PartitionHandle without hiding
// or deleting data. Close is idempotent and concurrent callers block until
// teardown completes.
func (e *Engine) Close() error {
	e.closeMu.Lock()
	if e.isClosed {
		e.closeMu.Unlock()
		<-e.closeDone
		return e.closeErr
	}
	e.isClosed = true
	cancel := e.closeCancel
	e.closeMu.Unlock()

	var prevOps uint64
	for {
		cur := e.opState.Load()
		if e.opState.CompareAndSwap(cur, cur|engClosingBit) {
			prevOps = cur
			break
		}
	}
	if prevOps&engCountMask == 0 {
		close(e.opsDrained)
	}

	defer close(e.closeDone)
	defer releaseGroupGate(e.groupGate)

	cancel()
	<-e.opsDrained

	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	err := e.backend.Close()
	e.closeErr = err
	return err
}

// keyScratch holds stack-sized key buffers pooled across read operations.
type keyScratch struct {
	buf1 [maxPhysKeyLen]byte
	buf2 [maxPhysKeyLen]byte
	buf3 [maxKeyLen]byte
}

var scratchPool = sync.Pool{
	New: func() any { return new(keyScratch) },
}

// pinnedCloser releases the iterator and Engine op refcount backing a Pinned
// value. It is never pooled so double-Release cannot alias another reader.
type pinnedCloser struct {
	closed atomic.Bool
	iter   poolIter
	eng    *Engine
}

func (c *pinnedCloser) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	defer func() {
		if c.eng != nil {
			c.eng.releaseSnap()
		}
	}()
	return c.iter.Close()
}

// pebblePinnedGet combines the PartitionIter and Engine op closer into a single
// heap allocation for the Pebble hot Get/GetWithMaxBytes path. It is never
// pooled so double-Release cannot alias another reader.
type pebblePinnedGet struct {
	closed atomic.Bool
	iter   pebblepool.PartitionIter
	eng    *Engine
}

func (c *pebblePinnedGet) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	defer c.eng.releaseSnap()
	return c.iter.Close()
}

// GetMeta reads the meta record of k without reading its value record.
func (e *Engine) GetMeta(k kvstore.Key) (meta kvstore.Meta, found bool, err error) {
	if err := e.acquireSnap(); err != nil {
		return kvstore.Meta{}, false, err
	}
	defer e.releaseSnap()

	r := scratchPool.Get().(*keyScratch)
	defer scratchPool.Put(r)

	n := encodeKeyPrefix(r.buf1[:], k)
	r.buf1[n] = suffixMeta

	raw, ok, err := e.backend.GetInto(r.buf2[:0], r.buf1[:n+1])
	if err != nil || !ok {
		return kvstore.Meta{}, false, err
	}
	m, err := decodeMeta(raw)
	if err != nil {
		return kvstore.Meta{}, false, err
	}
	return m, true, nil
}

// Get reads the meta record and value record of k through one iterator so both
// observe the same committed Apply. The returned Pinned slice is 3-index
// bounded (cap == len) and valid until Release.
func (e *Engine) Get(k kvstore.Key) (kvstore.Meta, kvengine.Pinned, bool, error) {
	return e.GetWithMaxBytes(k, -1)
}

// GetWithMaxBytes reads the meta record of k and, when maxValBytes >= 0 and
// meta.ValueLen exceeds maxValBytes, returns (meta, Pinned{}, true,
// kvstore.ErrTooLarge) without seeking or loading the value record.
func (e *Engine) GetWithMaxBytes(k kvstore.Key, maxValBytes int) (kvstore.Meta, kvengine.Pinned, bool, error) {
	if err := e.acquireSnap(); err != nil {
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	if pb, isPebble := e.backend.(*pebbleBackend); isPebble {
		return e.getWithMaxBytesPebble(pb, k, maxValBytes)
	}
	return e.getWithMaxBytesGeneric(k, maxValBytes)
}

func (e *Engine) getWithMaxBytesPebble(pb *pebbleBackend, k kvstore.Key, maxValBytes int) (kvstore.Meta, kvengine.Pinned, bool, error) {
	handedOff := false
	// Register releaseSnap in its own outer defer so a panic inside iter.Close()
	// can never skip e.releaseSnap() and deadlock Engine.Close().
	defer func() {
		if !handedOff {
			e.releaseSnap()
		}
	}()

	r := scratchPool.Get().(*keyScratch)
	defer scratchPool.Put(r)

	n := encodeKeyPrefix(r.buf1[:], k)
	r.buf1[n] = suffixMeta
	metaKey := r.buf1[:n+1]

	copy(r.buf2[:n], r.buf1[:n])
	r.buf2[n] = suffixValue
	valueKey := r.buf2[:n+1]

	pg := &pebblePinnedGet{eng: e}
	if err := pb.h.OpenIterInto(&pg.iter, nil, nil); err != nil {
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	iterOpen := true
	defer func() {
		if !handedOff && iterOpen {
			_ = pg.iter.Close()
		}
	}()

	if !pg.iter.SeekPrefixGE(metaKey) {
		err := pg.iter.Error()
		cerr := pg.iter.Close()
		iterOpen = false
		if err == nil {
			err = cerr
		}
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	mv, err := pg.iter.ValueAndErr()
	if err != nil {
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	m, err := decodeMeta(mv)
	if err != nil {
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	if maxValBytes >= 0 && uint64(m.ValueLen) > uint64(maxValBytes) {
		cerr := pg.iter.Close()
		iterOpen = false
		if cerr != nil {
			return kvstore.Meta{}, kvengine.Pinned{}, false, cerr
		}
		return m, kvengine.Pinned{}, true, kvstore.ErrTooLarge
	}

	e.valueReads.Add(1)
	if !pg.iter.SeekPrefixGE(valueKey) {
		err := pg.iter.Error()
		if err == nil {
			err = errNoValue
		}
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	v, err := pg.iter.ValueAndErr()
	if err != nil {
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	handedOff = true
	return m, kvengine.NewPinned(v, pg), true, nil
}

func (e *Engine) getWithMaxBytesGeneric(k kvstore.Key, maxValBytes int) (kvstore.Meta, kvengine.Pinned, bool, error) {
	handedOff := false
	// Register releaseSnap in its own outer defer so a panic inside it.Close()
	// can never skip e.releaseSnap() and deadlock Engine.Close().
	defer func() {
		if !handedOff {
			e.releaseSnap()
		}
	}()
	var it poolIter
	defer func() {
		if !handedOff && it != nil {
			_ = it.Close()
		}
	}()

	r := scratchPool.Get().(*keyScratch)
	defer scratchPool.Put(r)

	n := encodeKeyPrefix(r.buf1[:], k)
	r.buf1[n] = suffixMeta
	metaKey := r.buf1[:n+1]

	copy(r.buf2[:n], r.buf1[:n])
	r.buf2[n] = suffixValue
	valueKey := r.buf2[:n+1]

	copy(r.buf3[:n], r.buf1[:n])
	r.buf3[n] = suffixValue + 1
	upperKey := r.buf3[:n+1]

	var err error
	it, err = e.backend.NewIter(metaKey, upperKey)
	if err != nil {
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}

	if !it.SeekPrefixGE(metaKey) {
		err := it.Error()
		cerr := it.Close()
		it = nil
		if err == nil {
			err = cerr
		}
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	mv, err := it.ValueAndErr()
	if err != nil {
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	m, err := decodeMeta(mv)
	if err != nil {
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	if maxValBytes >= 0 && uint64(m.ValueLen) > uint64(maxValBytes) {
		cerr := it.Close()
		it = nil
		if cerr != nil {
			return kvstore.Meta{}, kvengine.Pinned{}, false, cerr
		}
		return m, kvengine.Pinned{}, true, kvstore.ErrTooLarge
	}

	e.valueReads.Add(1)
	if !it.SeekPrefixGE(valueKey) {
		err := it.Error()
		if err == nil {
			err = errNoValue
		}
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	v, err := it.ValueAndErr()
	if err != nil {
		return kvstore.Meta{}, kvengine.Pinned{}, false, err
	}
	v = v[:len(v):len(v)]
	closer := &pinnedCloser{
		iter: it,
		eng:  e,
	}
	handedOff = true
	return m, kvengine.NewPinned(v, closer), true, nil
}

// GetListItemSeq looks up the arrival number and value byte length of itemID
// in list k using the ID index.
func (e *Engine) GetListItemSeq(k kvstore.Key, itemID string) (seq uint64, valLen uint32, found bool, err error) {
	if len(itemID) > kvstore.MaxItemIDLen {
		return 0, 0, false, nil
	}
	if err := e.acquireSnap(); err != nil {
		return 0, 0, false, err
	}
	defer e.releaseSnap()

	r := scratchPool.Get().(*keyScratch)
	defer scratchPool.Put(r)

	idKey := encodeListIDKeyString(&r.buf1, k, itemID)
	raw, ok, err := e.backend.GetInto(r.buf2[:0], idKey)
	if err != nil || !ok {
		return 0, 0, false, err
	}
	seq, valLen, err = decodeListIDValue(raw)
	if err != nil {
		return 0, 0, false, err
	}
	return seq, valLen, true, nil
}

// ScanListItems scans list k's items with minSeq <= seq <= maxSeq in ascending
// arrival order, stopping early when fn returns false.
func (e *Engine) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	if maxSeq == 0 || minSeq > maxSeq {
		return nil
	}
	if err := e.acquireSnap(); err != nil {
		return err
	}
	defer e.releaseSnap()
	return scanListItems(e.backend, k, minSeq, maxSeq, fn)
}

func scanListItems(src poolIterSource, k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) (err error) {
	if maxSeq == 0 || minSeq > maxSeq {
		return nil
	}
	r := scratchPool.Get().(*keyScratch)
	defer scratchPool.Put(r)

	prefixLen := encodeKeyPrefix(r.buf1[:], k)
	r.buf1[prefixLen] = suffixListItem
	binary.BigEndian.PutUint64(r.buf1[prefixLen+1:prefixLen+1+seqLen], minSeq)
	lower := r.buf1[:prefixLen+1+seqLen]

	copy(r.buf2[:prefixLen], r.buf1[:prefixLen])
	var upper []byte
	if maxSeq == math.MaxUint64 {
		r.buf2[prefixLen] = suffixListID
		upper = r.buf2[:prefixLen+1]
	} else {
		r.buf2[prefixLen] = suffixListItem
		binary.BigEndian.PutUint64(r.buf2[prefixLen+1:prefixLen+1+seqLen], maxSeq+1)
		upper = r.buf2[:prefixLen+1+seqLen]
	}

	it, err := src.NewIter(lower, upper)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := it.Close(); err == nil {
			err = cerr
		}
	}()

	minItemKeyLen := prefixLen + 1 + seqLen
	for ok := it.First(); ok; ok = it.Next() {
		lk := it.LogicalKey()
		if len(lk) < minItemKeyLen || len(lk) > minItemKeyLen+kvstore.MaxItemIDLen || lk[prefixLen] != suffixListItem {
			return errBadKey
		}
		seq := binary.BigEndian.Uint64(lk[prefixLen+1 : minItemKeyLen])
		itemID := string(lk[minItemKeyLen:])
		v, err := it.ValueAndErr()
		if err != nil {
			return err
		}
		if !fn(seq, itemID, v[:len(v):len(v)]) {
			break
		}
	}
	return it.Error()
}

// ScanListWithMeta reads k's meta record and scans its items in [minSeq, maxSeq]
// through one iterator so header validation and item reads observe the same
// committed Apply.
func (e *Engine) ScanListWithMeta(
	k kvstore.Key,
	minSeq, maxSeq uint64,
	checkMeta func(kvstore.Meta) bool,
	fn func(seq uint64, itemID string, val []byte) bool,
) (meta kvstore.Meta, found bool, err error) {
	if err := e.acquireSnap(); err != nil {
		return kvstore.Meta{}, false, err
	}
	defer e.releaseSnap()

	r := scratchPool.Get().(*keyScratch)
	defer scratchPool.Put(r)

	prefixLen := encodeKeyPrefix(r.buf1[:], k)
	r.buf1[prefixLen] = suffixMeta
	lower := r.buf1[:prefixLen+1]

	copy(r.buf2[:prefixLen], r.buf1[:prefixLen])
	var upper []byte
	if maxSeq == math.MaxUint64 {
		r.buf2[prefixLen] = suffixListID
		upper = r.buf2[:prefixLen+1]
	} else {
		r.buf2[prefixLen] = suffixListItem
		binary.BigEndian.PutUint64(r.buf2[prefixLen+1:prefixLen+1+seqLen], maxSeq+1)
		upper = r.buf2[:prefixLen+1+seqLen]
	}

	it, err := e.backend.NewIter(lower, upper)
	if err != nil {
		return kvstore.Meta{}, false, err
	}
	defer func() {
		if cerr := it.Close(); err == nil && cerr != nil {
			err = cerr
			found = false
		}
	}()

	if !it.First() {
		return kvstore.Meta{}, false, it.Error()
	}
	lk := it.LogicalKey()
	if len(lk) != prefixLen+1 || lk[prefixLen] != suffixMeta {
		return kvstore.Meta{}, false, it.Error()
	}
	mv, err := it.ValueAndErr()
	if err != nil {
		return kvstore.Meta{}, false, err
	}
	m, err := decodeMeta(mv)
	if err != nil {
		return kvstore.Meta{}, false, err
	}
	if checkMeta != nil && !checkMeta(m) {
		return m, true, nil
	}
	if maxSeq == 0 || minSeq > maxSeq {
		return m, true, nil
	}

	var seekBuf [maxKeyLen + seqLen]byte
	copy(seekBuf[:prefixLen], r.buf1[:prefixLen])
	seekBuf[prefixLen] = suffixListItem
	binary.BigEndian.PutUint64(seekBuf[prefixLen+1:prefixLen+1+seqLen], minSeq)
	minItemKeyLen := prefixLen + 1 + seqLen
	for ok := it.SeekGE(seekBuf[:minItemKeyLen]); ok; ok = it.Next() {
		lk := it.LogicalKey()
		if len(lk) < minItemKeyLen || len(lk) > minItemKeyLen+kvstore.MaxItemIDLen || lk[prefixLen] != suffixListItem {
			return kvstore.Meta{}, false, errBadKey
		}
		seq := binary.BigEndian.Uint64(lk[prefixLen+1 : minItemKeyLen])
		itemID := string(lk[minItemKeyLen:])
		v, err := it.ValueAndErr()
		if err != nil {
			return kvstore.Meta{}, false, err
		}
		if !fn(seq, itemID, v[:len(v):len(v)]) {
			break
		}
	}
	if err := it.Error(); err != nil {
		return kvstore.Meta{}, false, err
	}
	return m, true, nil
}

// ScanMeta calls fn for meta records in logical key order starting strictly
// after cursor (or at the first key when cursor is nil), stopping when fn
// returns false or limit records were emitted. Returns a copied logical cursor
// or nil when the end of the partition is reached.
func (e *Engine) ScanMeta(cursor []byte, limit int, fn func(kvstore.Key, kvstore.Meta) bool) (next []byte, err error) {
	if limit <= 0 {
		return nil, fmt.Errorf("statestore/kvpool: scan limit %d", limit)
	}
	var lower []byte
	if cursor != nil {
		ck, suffix, err := decodeKey(cursor)
		if err != nil || suffix != suffixMeta {
			return nil, fmt.Errorf("statestore/kvpool: scan cursor: %w", errBadKey)
		}
		lower = make([]byte, len(cursor))
		copy(lower, cursor)
		if ck.Kind == kvstore.KindList {
			lower[len(lower)-1] = suffixListEnd
		} else {
			lower[len(lower)-1] = suffixValue + 1
		}
	}

	if err := e.acquireSnap(); err != nil {
		return nil, err
	}
	defer e.releaseSnap()

	it, err := e.backend.NewIter(lower, keysEnd)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := it.Close(); err == nil {
			err = cerr
		}
	}()

	var skipBuf [maxPhysKeyLen]byte
	n := 0
	for ok := it.First(); ok; {
		lk := it.LogicalKey()
		k, prefixLen, suffix, err := decodeKeyPrefix(lk)
		if err != nil {
			return nil, err
		}
		switch suffix {
		case suffixMeta:
			if len(lk) != prefixLen+1 {
				return nil, errBadKey
			}
			mv, err := it.ValueAndErr()
			if err != nil {
				return nil, err
			}
			m, err := decodeMeta(mv)
			if err != nil {
				return nil, err
			}
			n++
			if !fn(k, m) || n == limit {
				out := make([]byte, len(lk))
				copy(out, lk)
				return out[:len(out):len(out)], nil
			}
			if k.Kind == kvstore.KindList {
				copy(skipBuf[:prefixLen], lk[:prefixLen])
				skipBuf[prefixLen] = suffixListEnd
				ok = it.SeekGE(skipBuf[:prefixLen+1])
			} else {
				ok = it.Next()
			}
		case suffixValue:
			if len(lk) != prefixLen+1 {
				return nil, errBadKey
			}
			ok = it.Next()
		case suffixListItem, suffixListID:
			copy(skipBuf[:prefixLen], lk[:prefixLen])
			skipBuf[prefixLen] = suffixListEnd
			ok = it.SeekGE(skipBuf[:prefixLen+1])
		default:
			return nil, errBadKey
		}
	}
	return nil, it.Error()
}

type kvpoolListSnapshot struct {
	mu      sync.RWMutex
	closed  bool
	snap    poolSnapshot
	onClose func()
}

func (s *kvpoolListSnapshot) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return pebblepool.ErrClosed
	}
	return scanListItems(s.snap, k, minSeq, maxSeq, fn)
}

func (s *kvpoolListSnapshot) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	snap := s.snap
	onClose := s.onClose
	s.snap = nil
	s.onClose = nil
	defer func() {
		if onClose != nil {
			onClose()
		}
	}()
	return snap.Close()
}

// NewListSnapshot captures an immutable point-in-time snapshot pinned to this
// partition incarnation for scanning list items off-lock.
func (e *Engine) NewListSnapshot(_ kvstore.Key) (kvengine.ListSnapshot, error) {
	if err := e.acquireSnap(); err != nil {
		return nil, err
	}
	handedOff := false
	defer func() {
		if !handedOff {
			e.releaseSnap()
		}
	}()
	snap, err := e.backend.NewSnapshot()
	if err != nil {
		return nil, err
	}
	handedOff = true
	return &kvpoolListSnapshot{
		snap:    snap,
		onClose: e.releaseSnap,
	}, nil
}

type kvpoolRangeSnapshot struct {
	mu         sync.RWMutex
	closed     bool
	snap       poolSnapshot
	valueReads *atomic.Int64
	onClose    func()
}

func (s *kvpoolRangeSnapshot) ScanRange(
	dirKey kvstore.Key,
	lower, upper string,
	lowerExclusive, keysOnly, reverse bool,
	wantValue func(name string, meta kvstore.Meta) bool,
	fn func(name string, meta kvstore.Meta, val []byte) bool,
) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return pebblepool.ErrClosed
	}
	return scanRange(s.snap, s.valueReads, dirKey, lower, upper, lowerExclusive, keysOnly, reverse, wantValue, fn)
}

func (s *kvpoolRangeSnapshot) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	snap := s.snap
	onClose := s.onClose
	s.snap = nil
	s.onClose = nil
	defer func() {
		if onClose != nil {
			onClose()
		}
	}()
	return snap.Close()
}

// NewRangeSnapshot captures an immutable point-in-time snapshot pinned to this
// partition incarnation for scanning directory entries off-lock.
func (e *Engine) NewRangeSnapshot() (kvengine.RangeSnapshot, error) {
	if err := e.acquireSnap(); err != nil {
		return nil, err
	}
	handedOff := false
	defer func() {
		if !handedOff {
			e.releaseSnap()
		}
	}()
	snap, err := e.backend.NewSnapshot()
	if err != nil {
		return nil, err
	}
	handedOff = true
	return &kvpoolRangeSnapshot{
		snap:       snap,
		valueReads: &e.valueReads,
		onClose:    e.releaseSnap,
	}, nil
}

func scanRange(
	src poolIterSource,
	valueReads *atomic.Int64,
	dirKey kvstore.Key,
	lower, upper string,
	lowerExclusive, keysOnly, reverse bool,
	wantValue func(name string, meta kvstore.Meta) bool,
	fn func(name string, meta kvstore.Meta, val []byte) bool,
) (err error) {
	if lower != "" && upper != "" && lower >= upper {
		return nil
	}
	if len(lower) > kvstore.MaxNameLen || len(upper) > kvstore.MaxNameLen {
		return kvstore.ErrInvalidArg
	}
	r := scratchPool.Get().(*keyScratch)
	defer scratchPool.Put(r)

	dirPrefixLen := encodeDirPrefix(r.buf1[:], dirKey)
	lowerLen := dirPrefixLen + copy(r.buf1[dirPrefixLen:], lower)
	if lower != "" && lowerExclusive {
		// Seek strictly past both suffixMeta (0) and suffixValue (1) of lower
		// without touching its value blob; any longer name sharing lower as a
		// prefix has its next byte >= 0x2d > 0x00 and sorts strictly above this.
		r.buf1[lowerLen] = 0
		r.buf1[lowerLen+1] = suffixValue + 1
		lowerLen += 2
	}
	lowerBound := r.buf1[:lowerLen]

	copy(r.buf2[:dirPrefixLen], r.buf1[:dirPrefixLen])
	var upperBound []byte
	if upper == "" {
		// dirPrefix ends with 0x00 terminating dir; flipping that byte to 0x01
		// bounds the scan tightly above every key in this directory and below
		// any other directory (all valid directory bytes are >= 0x2d).
		r.buf2[dirPrefixLen-1] = 1
		upperBound = r.buf2[:dirPrefixLen]
	} else {
		upperLen := dirPrefixLen + copy(r.buf2[dirPrefixLen:], upper)
		upperBound = r.buf2[:upperLen]
	}
	if bytes.Compare(lowerBound, upperBound) >= 0 {
		return nil
	}

	it, err := src.NewIter(lowerBound, upperBound)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := it.Close(); err == nil {
			err = cerr
		}
	}()

	if !reverse {
		for ok := it.First(); ok; ok = it.Next() {
			lk := it.LogicalKey()
			if len(lk) < dirPrefixLen+3 || lk[len(lk)-2] != 0 {
				return errBadKey
			}
			suffix := lk[len(lk)-1]
			nameBytes := lk[dirPrefixLen : len(lk)-2]
			if len(nameBytes) > kvstore.MaxNameLen || indexZero(nameBytes) >= 0 {
				return errBadKey
			}
			switch suffix {
			case suffixMeta:
				mv, err := it.ValueAndErr()
				if err != nil {
					return err
				}
				m, err := decodeMeta(mv)
				if err != nil {
					return err
				}
				name := string(nameBytes)
				if keysOnly {
					if !fn(name, m, nil) {
						return it.Error()
					}
					continue
				}
				if wantValue != nil && !wantValue(name, m) {
					if !fn(name, m, nil) {
						return it.Error()
					}
					// Skip the paired suffixValue without calling ValueAndErr
					// so Pebble never reads its blob file.
					expectedLen := dirPrefixLen + len(name) + 2
					if !it.Next() {
						if err := it.Error(); err != nil {
							return err
						}
						return errNoValue
					}
					vlk := it.LogicalKey()
					if len(vlk) != expectedLen || vlk[len(vlk)-1] != suffixValue || vlk[len(vlk)-2] != 0 ||
						string(vlk[dirPrefixLen:len(vlk)-2]) != name {
						return errNoValue
					}
					continue
				}
				expectedLen := dirPrefixLen + len(name) + 2
				if !it.Next() {
					if err := it.Error(); err != nil {
						return err
					}
					return errNoValue
				}
				vlk := it.LogicalKey()
				if len(vlk) != expectedLen || vlk[len(vlk)-1] != suffixValue || vlk[len(vlk)-2] != 0 ||
					string(vlk[dirPrefixLen:len(vlk)-2]) != name {
					return errNoValue
				}
				if valueReads != nil {
					valueReads.Add(1)
				}
				val, err := it.ValueAndErr()
				if err != nil {
					return err
				}
				if !fn(name, m, val[:len(val):len(val)]) {
					return it.Error()
				}
			case suffixValue:
				if !keysOnly {
					return errBadKey
				}
			default:
				return errBadKey
			}
		}
		return it.Error()
	}

	for ok := it.Last(); ok; ok = it.Prev() {
		lk := it.LogicalKey()
		if len(lk) < dirPrefixLen+3 || lk[len(lk)-2] != 0 {
			return errBadKey
		}
		suffix := lk[len(lk)-1]
		nameBytes := lk[dirPrefixLen : len(lk)-2]
		if len(nameBytes) > kvstore.MaxNameLen || indexZero(nameBytes) >= 0 {
			return errBadKey
		}
		if keysOnly {
			if suffix == suffixValue {
				continue
			}
			if suffix != suffixMeta {
				return errBadKey
			}
			mv, err := it.ValueAndErr()
			if err != nil {
				return err
			}
			m, err := decodeMeta(mv)
			if err != nil {
				return err
			}
			if !fn(string(nameBytes), m, nil) {
				return it.Error()
			}
			continue
		}
		switch suffix {
		case suffixValue:
			name := string(nameBytes)
			expectedLen := dirPrefixLen + len(name) + 2
			// Step to suffixMeta first so wantValue can reject skipped/oversized
			// keys before calling ValueAndErr on the value blob.
			if !it.Prev() {
				if err := it.Error(); err != nil {
					return err
				}
				return errBadKey
			}
			mlk := it.LogicalKey()
			if len(mlk) != expectedLen || mlk[len(mlk)-1] != suffixMeta || mlk[len(mlk)-2] != 0 ||
				string(mlk[dirPrefixLen:len(mlk)-2]) != name {
				return errBadKey
			}
			mv, err := it.ValueAndErr()
			if err != nil {
				return err
			}
			m, err := decodeMeta(mv)
			if err != nil {
				return err
			}
			if wantValue != nil && !wantValue(name, m) {
				if !fn(name, m, nil) {
					return it.Error()
				}
				continue
			}
			if !it.Next() {
				if err := it.Error(); err != nil {
					return err
				}
				return errNoValue
			}
			vlk := it.LogicalKey()
			if len(vlk) != expectedLen || vlk[len(vlk)-1] != suffixValue || vlk[len(vlk)-2] != 0 ||
				string(vlk[dirPrefixLen:len(vlk)-2]) != name {
				return errNoValue
			}
			if valueReads != nil {
				valueReads.Add(1)
			}
			v, err := it.ValueAndErr()
			if err != nil {
				return err
			}
			if !fn(name, m, v[:len(v):len(v)]) {
				return it.Error()
			}
			// Step back to suffixMeta so the loop's it.Prev() moves directly to
			// the previous key's suffixValue.
			if !it.Prev() {
				return it.Error()
			}
		case suffixMeta:
			return errNoValue
		default:
			return errBadKey
		}
	}
	return it.Error()
}

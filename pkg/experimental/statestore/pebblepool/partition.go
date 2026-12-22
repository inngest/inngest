package pebblepool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/cockroachdb/pebble/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// partitionIncState holds canonical per-incarnation state shared by all open
// PartitionHandles bound to the same (groupID, partID, incarnation). Sharing
// applyMu, stateMu, meta, and hidden across sibling handles prevents stale
// metadata clobbers and unserialized concurrent Apply/ApplyControlMeta/Ingest
// races across duplicate open handles.
type partitionIncState struct {
	applyMu applyMutex

	incarnation uint64
	prefix      [DataPrefixLen]byte
	upper       [DataPrefixLen]byte
	prefixSlice []byte
	upperSlice  []byte
	incPin      *atomic.Int64

	// stateMu guards meta, hidden, createdWriteSeq, and per-handle closed flags.
	stateMu         lockrank.RWMutex[lockrank.PebblePoolState]
	meta            PartitionMeta
	hidden          bool
	createdWriteSeq uint64
}

func newPartitionIncState(partID partition.PartitionID, meta PartitionMeta, pin *atomic.Int64, createdWriteSeq uint64) (*partitionIncState, error) {
	lower, err := DataLowerBound(partID, meta.Incarnation)
	if err != nil {
		return nil, err
	}
	upper, err := DataUpperBound(partID, meta.Incarnation)
	if err != nil {
		return nil, err
	}
	if pin == nil {
		pin = new(atomic.Int64)
	}
	st := &partitionIncState{
		incarnation:     meta.Incarnation,
		incPin:          pin,
		meta:            meta,
		hidden:          meta.State == StateDeleted,
		createdWriteSeq: createdWriteSeq,
	}
	copy(st.prefix[:], lower)
	copy(st.upper[:], upper)
	st.prefixSlice = st.prefix[:]
	st.upperSlice = st.upper[:]
	return st, nil
}

// PartitionHandle provides concurrency-safe, prefix-isolated access to one
// logical partition (groupID, partID) bound to a specific incarnation inside a DB.
//
// Each incarnation owns its own shared applyMu while each handle owns a
// reusable *pebble.Batch so sibling partitions apply concurrently without
// cross-partition head-of-line blocking, and sibling handles for the same
// incarnation serialize cleanly with a single canonical PartitionMeta.
type PartitionHandle struct {
	db      *DB
	groupID uint32
	partID  partition.PartitionID
	shared  *partitionIncState

	// Guarded by shared.applyMu:
	batch              *pebble.Batch
	hideApplied        bool
	hideFlushed        bool
	hideReclaimedEpoch uint64
	hideGroupLSN       uint64

	// Guarded by shared.stateMu:
	closed bool
}

func newPartitionHandle(d *DB, groupID uint32, partID partition.PartitionID, meta PartitionMeta) (*PartitionHandle, error) {
	st, err := newPartitionIncState(partID, meta, nil, 0)
	if err != nil {
		return nil, err
	}
	return &PartitionHandle{
		db:      d,
		groupID: groupID,
		partID:  partID,
		batch:   d.pebble.NewBatch(),
		shared:  st,
	}, nil
}

// CreatePartition allocates a fresh monotonic incarnation and creates a new
// StateActive partition metadata entry at [0x01][groupID][partID]. It fails
// with ErrPartitionExists if an active or frozen entry already exists.
func (d *DB) CreatePartition(_ context.Context, groupID uint32, partID partition.PartitionID, epoch uint64) (*PartitionHandle, error) {
	if !partID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	if err := d.acquireOp(); err != nil {
		return nil, err
	}
	defer d.releaseOp()

	d.incMu.Lock()
	defer d.incMu.Unlock()

	existing, found, err := d.readPartitionMetaUnchecked(groupID, partID)
	if err != nil {
		return nil, err
	}
	if found && existing.State != StateDeleted {
		return nil, fmt.Errorf("%w: group=%d part=%d", ErrPartitionExists, groupID, partID)
	}
	if d.nextIncarnation >= math.MaxUint64-1 {
		return nil, ErrIncarnationExhaust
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
	b := d.pebble.NewBatch()
	var cBuf [counterValLen]byte
	var mkBuf [PartMetaKeyLen]byte
	var mvBuf [partMetaValLen]byte
	mv, err := EncodePartMeta(&mvBuf, meta)
	if err != nil {
		_ = b.Close()
		return nil, err
	}
	if err := b.Set(counterKey, encodeCounterVal(&cBuf, inc), nil); err != nil {
		_ = b.Close()
		return nil, err
	}
	if err := b.Set(EncodePartMetaKey(&mkBuf, groupID, partID), mv, nil); err != nil {
		_ = b.Close()
		return nil, err
	}
	createSeq, applyErr := d.applyBatch(b)
	_ = b.Close()
	if applyErr != nil {
		return nil, applyErr
	}

	return d.openHandleLocked(groupID, partID, meta, createSeq)
}

// OpenPartition opens an existing active or frozen partition at (groupID, partID).
// Returns ErrPartitionNotFound if absent or StateDeleted.
func (d *DB) OpenPartition(groupID uint32, partID partition.PartitionID) (*PartitionHandle, error) {
	if !partID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	if err := d.acquireOp(); err != nil {
		return nil, err
	}
	defer d.releaseOp()

	d.incMu.Lock()
	defer d.incMu.Unlock()

	meta, found, err := d.readPartitionMetaUnchecked(groupID, partID)
	if err != nil {
		return nil, err
	}
	if !found || meta.State == StateDeleted {
		return nil, fmt.Errorf("%w: group=%d part=%d", ErrPartitionNotFound, groupID, partID)
	}
	return d.openHandleLocked(groupID, partID, meta, 0)
}

// OpenOrCreatePartition opens an existing active/frozen partition or atomically
// creates a new one with a fresh monotonic incarnation.
func (d *DB) OpenOrCreatePartition(_ context.Context, groupID uint32, partID partition.PartitionID, epoch uint64) (*PartitionHandle, error) {
	if !partID.Valid() {
		return nil, partition.ErrInvalidPartitionID
	}
	if err := d.acquireOp(); err != nil {
		return nil, err
	}
	defer d.releaseOp()

	d.incMu.Lock()
	defer d.incMu.Unlock()

	existing, found, err := d.readPartitionMetaUnchecked(groupID, partID)
	if err != nil {
		return nil, err
	}
	if found && existing.State != StateDeleted {
		return d.openHandleLocked(groupID, partID, existing, 0)
	}
	if d.nextIncarnation >= math.MaxUint64-1 {
		return nil, ErrIncarnationExhaust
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
	b := d.pebble.NewBatch()
	var cBuf [counterValLen]byte
	var mkBuf [PartMetaKeyLen]byte
	var mvBuf [partMetaValLen]byte
	mv, err := EncodePartMeta(&mvBuf, meta)
	if err != nil {
		_ = b.Close()
		return nil, err
	}
	if err := b.Set(counterKey, encodeCounterVal(&cBuf, inc), nil); err != nil {
		_ = b.Close()
		return nil, err
	}
	if err := b.Set(EncodePartMetaKey(&mkBuf, groupID, partID), mv, nil); err != nil {
		_ = b.Close()
		return nil, err
	}
	createSeq, applyErr := d.applyBatch(b)
	_ = b.Close()
	if applyErr != nil {
		return nil, applyErr
	}

	return d.openHandleLocked(groupID, partID, meta, createSeq)
}

// RecordPartitionTombstone durably records or raises ReclaimedBelowEpoch on
// [0x01][groupID][partID] (creating a StateDeleted tombstone if absent) so
// catchup snapshots and restarts never lose reclaim epochs.
func (d *DB) RecordPartitionTombstone(_ context.Context, groupID uint32, partID partition.PartitionID, reclaimedBelowEpoch uint64) error {
	if !partID.Valid() {
		return partition.ErrInvalidPartitionID
	}
	if reclaimedBelowEpoch == 0 {
		return nil
	}
	if err := d.acquireOp(); err != nil {
		return err
	}
	defer d.releaseOp()

	d.incMu.Lock()
	defer d.incMu.Unlock()

	existing, found, err := d.readPartitionMetaUnchecked(groupID, partID)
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
	b := d.pebble.NewBatch()
	defer func() { _ = b.Close() }()
	if bumpCounter {
		var cBuf [counterValLen]byte
		if err := b.Set(counterKey, encodeCounterVal(&cBuf, inc), nil); err != nil {
			return err
		}
	}
	if err := b.Set(EncodePartMetaKey(&mkBuf, groupID, partID), mv, nil); err != nil {
		return err
	}
	if _, err := d.applyBatch(b); err != nil {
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

// ClearGroupTombstones removes all StateDeleted [0x01][groupID][*] tombstone
// metadata entries so WipeForInstall does not carry stale pre-wipe reclaim
// floors into a freshly installed catchup snapshot.
func (d *DB) ClearGroupTombstones(_ context.Context, groupID uint32) error {
	if err := d.acquireOp(); err != nil {
		return err
	}
	defer d.releaseOp()

	d.incMu.Lock()
	defer d.incMu.Unlock()

	var lower [1 + 4]byte
	lower[0] = nsPartMeta
	lower[1] = byte(groupID >> 24)
	lower[2] = byte(groupID >> 16)
	lower[3] = byte(groupID >> 8)
	lower[4] = byte(groupID)

	var upper []byte
	if groupID == math.MaxUint32 {
		upper = partMetaUpper
	} else {
		var u [1 + 4]byte
		nextG := groupID + 1
		u[0] = nsPartMeta
		u[1] = byte(nextG >> 24)
		u[2] = byte(nextG >> 16)
		u[3] = byte(nextG >> 8)
		u[4] = byte(nextG)
		upper = u[:]
	}

	it, err := d.pebble.NewIter(&pebble.IterOptions{
		LowerBound: lower[:],
		UpperBound: upper,
	})
	if err != nil {
		return err
	}
	var toDelete [][]byte
	for ok := it.First(); ok; ok = it.Next() {
		v, verr := it.ValueAndErr()
		if verr != nil {
			_ = it.Close()
			return verr
		}
		m, derr := DecodePartMeta(v)
		if derr != nil {
			_ = it.Close()
			return derr
		}
		if m.State == StateDeleted {
			k := make([]byte, len(it.Key()))
			copy(k, it.Key())
			toDelete = append(toDelete, k)
		}
	}
	ierr := it.Error()
	cerr := it.Close()
	if ierr != nil {
		return ierr
	}
	if cerr != nil {
		return cerr
	}
	if len(toDelete) == 0 {
		return nil
	}
	b := d.pebble.NewBatch()
	defer func() { _ = b.Close() }()
	for _, k := range toDelete {
		if err := b.Delete(k, nil); err != nil {
			return err
		}
	}
	_, err = d.applyBatch(b)
	return err
}

// DB returns the underlying pool DB.
func (h *PartitionHandle) DB() *DB { return h.db }

// GroupID returns the replication group ID bound to this handle.
func (h *PartitionHandle) GroupID() uint32 { return h.groupID }

// PartitionID returns the logical partition ID bound to this handle.
func (h *PartitionHandle) PartitionID() partition.PartitionID { return h.partID }

// Incarnation returns the immutable physical incarnation bound to this handle.
func (h *PartitionHandle) Incarnation() uint64 {
	h.shared.stateMu.RLock()
	inc := h.shared.incarnation
	h.shared.stateMu.RUnlock()
	return inc
}

// Meta returns the handle's latest committed PartitionMeta.
func (h *PartitionHandle) Meta() PartitionMeta {
	h.shared.stateMu.RLock()
	m := h.shared.meta
	h.shared.stateMu.RUnlock()
	return m
}

// Close releases the handle's reusable Pebble batch and unregisters it from the
// DB handle registry. It does NOT hide or delete the partition's data or metadata.
func (h *PartitionHandle) Close() error {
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
	wasHidden := h.shared.hidden
	h.shared.stateMu.Unlock()
	h.db.unregisterHandleLocked(h, wasHidden)
	h.db.incMu.Unlock()

	if h.batch != nil {
		err := h.batch.Close()
		h.batch = nil
		return err
	}
	return nil
}

// PartitionWriter stages prefix-isolated mutations for a single partition
// inside a Pebble batch.
type PartitionWriter struct {
	batch   *pebble.Batch
	prefix  [DataPrefixLen]byte
	upper   [DataPrefixLen]byte
	keyBuf  []byte
	endBuf  []byte
	mutated bool
}

// Set writes logicalKey -> val under this partition incarnation's prefix.
func (w *PartitionWriter) Set(logicalKey, val []byte) error {
	w.mutated = true
	w.keyBuf = EncodeDataKey(w.keyBuf[:0], w.prefix, logicalKey)
	return w.batch.Set(w.keyBuf, val, nil)
}

// Delete deletes logicalKey under this partition incarnation's prefix.
func (w *PartitionWriter) Delete(logicalKey []byte) error {
	w.mutated = true
	w.keyBuf = EncodeDataKey(w.keyBuf[:0], w.prefix, logicalKey)
	return w.batch.Delete(w.keyBuf, nil)
}

// DeleteRange deletes logical keys in [startLogical, endLogical) strictly
// clamped within this partition incarnation's keyspace. Passing endLogical ==
// nil deletes through the end of this partition incarnation.
func (w *PartitionWriter) DeleteRange(startLogical, endLogical []byte) error {
	w.keyBuf = EncodeDataKey(w.keyBuf[:0], w.prefix, startLogical)
	var end []byte
	if endLogical == nil {
		end = w.upper[:]
	} else {
		w.endBuf = EncodeDataKey(w.endBuf[:0], w.prefix, endLogical)
		end = w.endBuf
	}
	cmp := bytes.Compare(w.keyBuf, end)
	if cmp > 0 {
		return fmt.Errorf("%w: DeleteRange start > end", ErrInvalidKey)
	}
	if cmp == 0 {
		return nil
	}
	w.mutated = true
	return w.batch.DeleteRange(w.keyBuf, end, nil)
}

// mergeApplyMeta validates and merges incoming meta against curMeta for regular
// data Apply (rejecting StateFrozen, StateDeleted, stale OwnershipEpoch, and
// regressive AppliedPartitionSeq while preserving non-zero fields when zero).
func mergeApplyMeta(curMeta PartitionMeta, inc uint64, meta PartitionMeta, groupAppliedLSN uint64) (PartitionMeta, error) {
	if curMeta.State == StateDeleted {
		return PartitionMeta{}, ErrPartitionDeleted
	}
	if curMeta.State == StateFrozen {
		return PartitionMeta{}, ErrPartitionFrozen
	}
	if meta.Version == 0 {
		meta.Version = PartitionMetaVersion
	}
	if meta.State == 0 {
		meta.State = curMeta.State
	}
	if meta.State == StateDeleted {
		return PartitionMeta{}, fmt.Errorf("%w: use HideAndScheduleReclaim to delete a partition", ErrInvalidMeta)
	}
	if !meta.State.Valid() {
		return PartitionMeta{}, fmt.Errorf("%w: invalid partition state %d", ErrInvalidMeta, meta.State)
	}
	if meta.Incarnation == 0 {
		meta.Incarnation = inc
	}
	if meta.Incarnation != inc {
		return PartitionMeta{}, fmt.Errorf("%w: handle inc=%d meta inc=%d", ErrIncarnationMismatch, inc, meta.Incarnation)
	}
	if meta.OwnershipEpoch == 0 {
		meta.OwnershipEpoch = curMeta.OwnershipEpoch
	} else if meta.OwnershipEpoch < curMeta.OwnershipEpoch {
		return PartitionMeta{}, fmt.Errorf("%w: meta epoch=%d < current epoch=%d", ErrStaleEpoch, meta.OwnershipEpoch, curMeta.OwnershipEpoch)
	}
	if groupAppliedLSN > 0 && meta.AppliedGroupLSN == 0 {
		meta.AppliedGroupLSN = groupAppliedLSN
	}
	if meta.AppliedGroupLSN == 0 {
		meta.AppliedGroupLSN = curMeta.AppliedGroupLSN
	}
	if meta.AppliedPartitionSeq == 0 {
		meta.AppliedPartitionSeq = curMeta.AppliedPartitionSeq
	} else if meta.AppliedPartitionSeq < curMeta.AppliedPartitionSeq {
		return PartitionMeta{}, fmt.Errorf("%w: meta partSeq=%d < current partSeq=%d", partition.ErrNonMonotonicSeq, meta.AppliedPartitionSeq, curMeta.AppliedPartitionSeq)
	}
	if meta.ReclaimedBelowEpoch < curMeta.ReclaimedBelowEpoch {
		meta.ReclaimedBelowEpoch = curMeta.ReclaimedBelowEpoch
	}
	if meta.StagingTargetGen < curMeta.StagingTargetGen {
		meta.StagingTargetGen = curMeta.StagingTargetGen
	}
	if meta.SnapDigest == 0 {
		meta.SnapDigest = curMeta.SnapDigest
	}
	return meta, nil
}

// mergeControlMeta validates and merges incoming control metadata against
// curMeta for ApplyControlMeta / Unfreeze. Allows updates while StateFrozen
// and permits StateFrozen -> StateActive transitions only when OwnershipEpoch
// strictly exceeds the frozen epoch (or current epoch when FrozenEpoch == 0).
func mergeControlMeta(curMeta PartitionMeta, inc uint64, meta PartitionMeta, groupAppliedLSN uint64) (PartitionMeta, error) {
	if curMeta.State == StateDeleted {
		return PartitionMeta{}, ErrPartitionDeleted
	}
	if meta.Version == 0 {
		meta.Version = PartitionMetaVersion
	}
	if meta.State == 0 {
		meta.State = curMeta.State
	}
	if meta.State == StateDeleted {
		return PartitionMeta{}, fmt.Errorf("%w: use HideAndScheduleReclaim to delete a partition", ErrInvalidMeta)
	}
	if !meta.State.Valid() {
		return PartitionMeta{}, fmt.Errorf("%w: invalid partition state %d", ErrInvalidMeta, meta.State)
	}
	if meta.Incarnation == 0 {
		meta.Incarnation = inc
	}
	if meta.Incarnation != inc {
		return PartitionMeta{}, fmt.Errorf("%w: handle inc=%d meta inc=%d", ErrIncarnationMismatch, inc, meta.Incarnation)
	}
	if meta.OwnershipEpoch == 0 {
		meta.OwnershipEpoch = curMeta.OwnershipEpoch
	} else if meta.OwnershipEpoch < curMeta.OwnershipEpoch {
		return PartitionMeta{}, fmt.Errorf("%w: meta epoch=%d < current epoch=%d", ErrStaleEpoch, meta.OwnershipEpoch, curMeta.OwnershipEpoch)
	}
	if curMeta.State == StateFrozen {
		if meta.State == StateFrozen {
			if meta.FrozenAtSeq == 0 {
				meta.FrozenAtSeq = curMeta.FrozenAtSeq
			}
			if meta.FrozenEpoch == 0 {
				meta.FrozenEpoch = curMeta.FrozenEpoch
			}
		} else {
			// Leaving StateFrozen (to StateActive or StateStaging) requires a
			// strictly higher OwnershipEpoch than the epoch at which the
			// partition was frozen (or current epoch if FrozenEpoch == 0).
			minEpoch := curMeta.FrozenEpoch
			if minEpoch == 0 {
				minEpoch = curMeta.OwnershipEpoch
			}
			if meta.OwnershipEpoch <= minEpoch {
				return PartitionMeta{}, fmt.Errorf("%w: leaving StateFrozen requires OwnershipEpoch > %d (got %d)", ErrStaleEpoch, minEpoch, meta.OwnershipEpoch)
			}
		}
	}
	if groupAppliedLSN > 0 && meta.AppliedGroupLSN == 0 {
		meta.AppliedGroupLSN = groupAppliedLSN
	}
	if meta.AppliedGroupLSN == 0 {
		meta.AppliedGroupLSN = curMeta.AppliedGroupLSN
	}
	if meta.AppliedPartitionSeq == 0 {
		meta.AppliedPartitionSeq = curMeta.AppliedPartitionSeq
	} else if meta.AppliedPartitionSeq < curMeta.AppliedPartitionSeq {
		return PartitionMeta{}, fmt.Errorf("%w: meta partSeq=%d < current partSeq=%d", partition.ErrNonMonotonicSeq, meta.AppliedPartitionSeq, curMeta.AppliedPartitionSeq)
	}
	if meta.ReclaimedBelowEpoch < curMeta.ReclaimedBelowEpoch {
		meta.ReclaimedBelowEpoch = curMeta.ReclaimedBelowEpoch
	}
	if meta.StagingTargetGen < curMeta.StagingTargetGen {
		meta.StagingTargetGen = curMeta.StagingTargetGen
	}
	if meta.SnapDigest == 0 {
		meta.SnapDigest = curMeta.SnapDigest
	}
	return meta, nil
}

// Apply atomically applies data mutations from fn under this partition's
// prefix, updates [0x01][groupID][partID] with meta, and (when
// groupAppliedLSN > 0) updates [0x00][groupID] in a single Pebble batch.
//
// Rejects writes on StateFrozen with ErrPartitionFrozen and StateDeleted with
// ErrPartitionDeleted. Preserves OwnershipEpoch when meta.OwnershipEpoch == 0
// and rejects meta.OwnershipEpoch < current with ErrStaleEpoch.
func (h *PartitionHandle) Apply(fn func(w *PartitionWriter) error, meta PartitionMeta, groupAppliedLSN uint64) error {
	h.shared.applyMu.Lock()
	defer h.shared.applyMu.Unlock()

	if err := h.db.acquireOp(); err != nil {
		return err
	}
	defer h.db.releaseOp()

	// Hold incMu.RLock across liveness check and applyBatch so sibling
	// partitions apply concurrently while HideAndScheduleReclaim and
	// ImportPartition replacement (incMu.Lock) serialize strictly against any
	// in-flight Apply on a retiring incarnation.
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

	b := h.batch
	b.Reset()
	defer b.Reset()

	if fn != nil {
		w := PartitionWriter{
			batch:  b,
			prefix: prefix,
			upper:  upper,
		}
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
	if err := b.Set(EncodePartMetaKey(&mkBuf, h.groupID, h.partID), mv, nil); err != nil {
		return err
	}

	var gs *groupLSNState
	if groupAppliedLSN > 0 {
		gs, err = h.db.groupLSNEntry(h.groupID)
		if err != nil {
			return err
		}
		gs.mu.Lock()
		defer gs.mu.Unlock()
		if groupAppliedLSN > gs.lsn.Load() {
			var gkBuf [GroupMetaKeyLen]byte
			var gvBuf [groupMetaValLen]byte
			if err := b.Set(
				EncodeGroupMetaKey(&gkBuf, h.groupID),
				EncodeGroupMeta(&gvBuf, GroupMeta{AppliedGroupLSN: groupAppliedLSN}),
				nil,
			); err != nil {
				return err
			}
		}
	}

	if _, err := h.db.applyBatch(b); err != nil {
		return err
	}
	if gs != nil {
		advanceAtomicMax(&gs.lsn, groupAppliedLSN)
	}

	h.shared.stateMu.Lock()
	h.shared.meta = meta
	h.shared.stateMu.Unlock()
	return nil
}

// ApplyControlMeta atomically updates [0x01][groupID][partID] (and optionally
// [0x00][groupID] when groupAppliedLSN > 0) without writing data keys.
// Unlike Apply, ApplyControlMeta is permitted on StateFrozen partitions (e.g.,
// to bump OwnershipEpoch or transition StateFrozen -> StateActive when
// OwnershipEpoch increases).
func (h *PartitionHandle) ApplyControlMeta(meta PartitionMeta, groupAppliedLSN uint64) error {
	h.shared.applyMu.Lock()
	defer h.shared.applyMu.Unlock()

	if err := h.db.acquireOp(); err != nil {
		return err
	}
	defer h.db.releaseOp()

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

	b := h.batch
	b.Reset()
	defer b.Reset()

	var mkBuf [PartMetaKeyLen]byte
	var mvBuf [partMetaValLen]byte
	mv, err := EncodePartMeta(&mvBuf, meta)
	if err != nil {
		return err
	}
	if err := b.Set(EncodePartMetaKey(&mkBuf, h.groupID, h.partID), mv, nil); err != nil {
		return err
	}

	var gs *groupLSNState
	if groupAppliedLSN > 0 {
		gs, err = h.db.groupLSNEntry(h.groupID)
		if err != nil {
			return err
		}
		gs.mu.Lock()
		defer gs.mu.Unlock()
		if groupAppliedLSN > gs.lsn.Load() {
			var gkBuf [GroupMetaKeyLen]byte
			var gvBuf [groupMetaValLen]byte
			if err := b.Set(
				EncodeGroupMetaKey(&gkBuf, h.groupID),
				EncodeGroupMeta(&gvBuf, GroupMeta{AppliedGroupLSN: groupAppliedLSN}),
				nil,
			); err != nil {
				return err
			}
		}
	}

	if _, err := h.db.applyBatch(b); err != nil {
		return err
	}
	if gs != nil {
		advanceAtomicMax(&gs.lsn, groupAppliedLSN)
	}

	h.shared.stateMu.Lock()
	h.shared.meta = meta
	h.shared.stateMu.Unlock()
	return nil
}

// Unfreeze transitions a StateFrozen partition back to StateActive at a
// strictly higher newEpoch, clearing FrozenAtSeq and FrozenEpoch.
func (h *PartitionHandle) Unfreeze(newEpoch uint64, groupAppliedLSN uint64) error {
	if newEpoch == 0 {
		return fmt.Errorf("%w: unfreeze requires non-zero epoch", ErrStaleEpoch)
	}
	return h.ApplyControlMeta(PartitionMeta{
		State:          StateActive,
		OwnershipEpoch: newEpoch,
	}, groupAppliedLSN)
}

// acquirePinnedRead checks handle liveness and pins (partID, inc) + DB op
// atomically under h.shared.stateMu.RLock using lock-free atomics (zero DB-wide
// mutexes) so HideAndScheduleReclaim / replacement + RunReclaimOnce cannot
// reclaim the incarnation before the caller finishes.
func (h *PartitionHandle) acquirePinnedRead() (prefix, upper [DataPrefixLen]byte, prefixSlice, upperSlice []byte, inc uint64, pin *atomic.Int64, err error) {
	h.shared.stateMu.RLock()
	if h.closed {
		h.shared.stateMu.RUnlock()
		return prefix, upper, nil, nil, 0, nil, ErrClosed
	}
	if h.shared.hidden {
		h.shared.stateMu.RUnlock()
		return prefix, upper, nil, nil, 0, nil, ErrPartitionDeleted
	}
	if err := h.db.acquireOp(); err != nil {
		h.shared.stateMu.RUnlock()
		return prefix, upper, nil, nil, 0, nil, err
	}
	pin = h.shared.incPin
	pin.Add(1)
	inc = h.shared.incarnation
	prefix = h.shared.prefix
	upper = h.shared.upper
	prefixSlice = h.shared.prefixSlice
	upperSlice = h.shared.upperSlice
	h.shared.stateMu.RUnlock()
	return prefix, upper, prefixSlice, upperSlice, inc, pin, nil
}

type physKeyScratch struct {
	buf [DataPrefixLen + 300]byte
}

var physKeyPool = sync.Pool{
	New: func() any { return new(physKeyScratch) },
}

// Get reads logicalKey from this partition and returns an owned copy of its
// value. Returns (nil, false, nil) if the key does not exist.
func (h *PartitionHandle) Get(logicalKey []byte) ([]byte, bool, error) {
	prefix, _, _, _, _, pin, err := h.acquirePinnedRead()
	if err != nil {
		return nil, false, err
	}
	defer h.db.releaseOp()
	defer pin.Add(-1)

	ks := physKeyPool.Get().(*physKeyScratch)
	defer physKeyPool.Put(ks)
	physKey := EncodeDataKey(ks.buf[:0], prefix, logicalKey)
	v, closer, err := h.db.pebble.Get(physKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	out := make([]byte, len(v))
	copy(out, v)
	if cerr := closer.Close(); cerr != nil {
		return nil, false, cerr
	}
	return out, true, nil
}

// GetInto reads logicalKey from this partition and appends its value into dst
// (zero heap allocations when cap(dst) >= len(val) and len(logicalKey) <= 300).
// Returns (dst, false, nil) if the key does not exist.
func (h *PartitionHandle) GetInto(dst, logicalKey []byte) ([]byte, bool, error) {
	prefix, _, _, _, _, pin, err := h.acquirePinnedRead()
	if err != nil {
		return dst, false, err
	}
	defer h.db.releaseOp()
	defer pin.Add(-1)

	ks := physKeyPool.Get().(*physKeyScratch)
	defer physKeyPool.Put(ks)
	physKey := EncodeDataKey(ks.buf[:0], prefix, logicalKey)
	v, closer, err := h.db.pebble.Get(physKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return dst, false, nil
	}
	if err != nil {
		return dst, false, err
	}
	dst = append(dst, v...)
	if cerr := closer.Close(); cerr != nil {
		return dst, false, cerr
	}
	return dst, true, nil
}

// GetView reads logicalKey from this partition and invokes fn with a zero-copy
// 3-index bounded (cap == len) value slice valid only for the duration of fn.
// Returns (false, nil) if the key does not exist. Performs zero heap
// allocations for logical keys up to 300 bytes.
func (h *PartitionHandle) GetView(logicalKey []byte, fn func(val []byte) error) (bool, error) {
	prefix, _, _, _, _, pin, err := h.acquirePinnedRead()
	if err != nil {
		return false, err
	}
	defer h.db.releaseOp()
	defer pin.Add(-1)

	ks := physKeyPool.Get().(*physKeyScratch)
	defer physKeyPool.Put(ks)
	physKey := EncodeDataKey(ks.buf[:0], prefix, logicalKey)
	v, closer, err := h.db.pebble.Get(physKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	closerClosed := false
	defer func() {
		if !closerClosed {
			_ = closer.Close()
		}
	}()
	fnErr := fn(v[:len(v):len(v)])
	closerClosed = true
	cerr := closer.Close()
	if fnErr != nil {
		return true, fnErr
	}
	if cerr != nil {
		return false, cerr
	}
	return true, nil
}

type pinnedCloser struct {
	closed atomic.Bool
	closer io.Closer
	db     *DB
	pin    *atomic.Int64
}

func (c *pinnedCloser) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	defer func() {
		c.pin.Add(-1)
		c.db.releaseOp()
	}()
	return c.closer.Close()
}

// GetPinned reads logicalKey without copying the value slice. The returned
// slice is 3-index bounded (cap == len) and valid until closer.Close() is called.
func (h *PartitionHandle) GetPinned(logicalKey []byte) ([]byte, io.Closer, bool, error) {
	prefix, _, _, _, _, pin, err := h.acquirePinnedRead()
	if err != nil {
		return nil, nil, false, err
	}
	ok := false
	var closer io.Closer
	defer func() {
		if !ok {
			if closer != nil {
				_ = closer.Close()
			}
			pin.Add(-1)
			h.db.releaseOp()
		}
	}()

	ks := physKeyPool.Get().(*physKeyScratch)
	defer physKeyPool.Put(ks)
	physKey := EncodeDataKey(ks.buf[:0], prefix, logicalKey)
	v, c, err := h.db.pebble.Get(physKey)
	if err != nil {
		if errors.Is(err, pebble.ErrNotFound) {
			return nil, nil, false, nil
		}
		return nil, nil, false, err
	}
	closer = c
	bounded := v[:len(v):len(v)]
	ok = true
	return bounded, &pinnedCloser{
		closer: closer,
		db:     h.db,
		pin:    pin,
	}, true, nil
}

// clampIterBounds computes non-nil physical [lower, upper) bounds strictly
// within [prefix, upperBound).
func clampIterBounds(prefix, upperBound [DataPrefixLen]byte, lowerLogical, upperLogical []byte) (lower, upper []byte) {
	if len(lowerLogical) == 0 {
		lower = make([]byte, DataPrefixLen)
		copy(lower, prefix[:])
	} else {
		lower = EncodeDataKey(nil, prefix, lowerLogical)
	}
	if upperLogical == nil {
		upper = make([]byte, DataPrefixLen)
		copy(upper, upperBound[:])
	} else {
		upper = EncodeDataKey(nil, prefix, upperLogical)
	}
	if bytes.Compare(lower, upper) > 0 {
		lower = upper
	}
	return lower, upper
}

// PartitionIter wraps a Pebble iterator strictly clamped to one partition
// incarnation's prefix [P, nextPrefix(P)).
type PartitionIter struct {
	iter    *pebble.Iterator
	db      *DB
	pin     *atomic.Int64
	prefix  [DataPrefixLen]byte
	seekBuf []byte
	seekArr [DataPrefixLen + 300]byte
	ownsPin bool
	closed  atomic.Bool
}

// OpenIterInto initializes dst as a strictly bounded iterator over
// [lowerLogical, upperLogical) without heap-allocating the PartitionIter struct
// itself. Passing nil bounds iterates over the full partition incarnation
// [P, nextPrefix(P)) with zero bound-slice allocations.
func (h *PartitionHandle) OpenIterInto(dst *PartitionIter, lowerLogical, upperLogical []byte) error {
	if dst == nil {
		return fmt.Errorf("%w: nil PartitionIter", ErrInvalidConfig)
	}
	prefix, upperBound, prefixSlice, upperSlice, _, pin, err := h.acquirePinnedRead()
	if err != nil {
		return err
	}
	ok := false
	var it *pebble.Iterator
	defer func() {
		if !ok {
			if it != nil {
				_ = it.Close()
			}
			pin.Add(-1)
			h.db.releaseOp()
		}
	}()

	var lower, upper []byte
	if len(lowerLogical) == 0 && upperLogical == nil && len(prefixSlice) == DataPrefixLen && len(upperSlice) == DataPrefixLen {
		lower = prefixSlice
		upper = upperSlice
	} else {
		lower, upper = clampIterBounds(prefix, upperBound, lowerLogical, upperLogical)
	}
	it, err = h.db.pebble.NewIter(&pebble.IterOptions{
		LowerBound:   lower,
		UpperBound:   upper,
		UseL6Filters: true,
	})
	if err != nil {
		return err
	}
	dst.iter = it
	dst.db = h.db
	dst.pin = pin
	dst.prefix = prefix
	dst.seekBuf = dst.seekArr[:0]
	dst.ownsPin = true
	dst.closed.Store(false)
	ok = true
	return nil
}

// NewIter opens a strictly bounded iterator over [lowerLogical, upperLogical).
// Passing nil bounds iterates over the full partition incarnation [P, nextPrefix(P));
// Pebble never receives nil bounds.
func (h *PartitionHandle) NewIter(lowerLogical, upperLogical []byte) (*PartitionIter, error) {
	dst := new(PartitionIter)
	if err := h.OpenIterInto(dst, lowerLogical, upperLogical); err != nil {
		return nil, err
	}
	return dst, nil
}

func (it *PartitionIter) First() bool { return it.iter.First() }
func (it *PartitionIter) Last() bool  { return it.iter.Last() }
func (it *PartitionIter) Next() bool  { return it.iter.Next() }
func (it *PartitionIter) Prev() bool  { return it.iter.Prev() }
func (it *PartitionIter) Valid() bool { return it.iter.Valid() }
func (it *PartitionIter) Error() error {
	return it.iter.Error()
}

func (it *PartitionIter) ensureSeekBuf() []byte {
	if it.seekBuf == nil {
		it.seekBuf = it.seekArr[:0]
	}
	return it.seekBuf[:0]
}

func (it *PartitionIter) SeekGE(logicalKey []byte) bool {
	it.seekBuf = EncodeDataKey(it.ensureSeekBuf(), it.prefix, logicalKey)
	return it.iter.SeekGE(it.seekBuf)
}

func (it *PartitionIter) SeekLT(logicalKey []byte) bool {
	it.seekBuf = EncodeDataKey(it.ensureSeekBuf(), it.prefix, logicalKey)
	return it.iter.SeekLT(it.seekBuf)
}

func (it *PartitionIter) SeekPrefixGE(logicalKey []byte) bool {
	it.seekBuf = EncodeDataKey(it.ensureSeekBuf(), it.prefix, logicalKey)
	return it.iter.SeekPrefixGE(it.seekBuf)
}

// LogicalKey returns the current key with the 17-byte physical prefix stripped,
// 3-index bounded (cap == len). Valid until the next iterator positioning call.
func (it *PartitionIter) LogicalKey() []byte {
	k := it.iter.Key()
	if len(k) < DataPrefixLen {
		return nil
	}
	return k[DataPrefixLen:len(k):len(k)]
}

// Value returns the current value slice, 3-index bounded (cap == len).
func (it *PartitionIter) Value() []byte {
	v := it.iter.Value()
	return v[:len(v):len(v)]
}

// ValueAndErr returns the current value slice (3-index bounded) and any lazy-load error.
func (it *PartitionIter) ValueAndErr() ([]byte, error) {
	v, err := it.iter.ValueAndErr()
	if err != nil {
		return nil, err
	}
	return v[:len(v):len(v)], nil
}

// Close closes the iterator and releases its incarnation pin (idempotent, panic-safe).
func (it *PartitionIter) Close() error {
	if !it.closed.CompareAndSwap(false, true) {
		return nil
	}
	if it.ownsPin {
		defer func() {
			it.pin.Add(-1)
			it.db.releaseOp()
		}()
	}
	return it.iter.Close()
}

// PartitionSnapshot holds a consistent Pebble snapshot pinned to one partition
// incarnation. Callers must call Close() when done.
type PartitionSnapshot struct {
	snap        *pebble.Snapshot
	db          *DB
	groupID     uint32
	partID      partition.PartitionID
	inc         uint64
	pin         *atomic.Int64
	prefix      [DataPrefixLen]byte
	upper       [DataPrefixLen]byte
	prefixSlice []byte
	upperSlice  []byte
	closed      atomic.Bool
}

// NewSnapshot opens a consistent snapshot pinned to this partition incarnation.
// Calling pebble.NewSnapshot while still holding h.shared.stateMu.RLock ensures
// linearizability against HideAndScheduleReclaimWithMeta and ImportPartition
// replacement (both of which acquire stateMu.Lock and set hidden=true strictly
// before applying [0x01]=StateDeleted/newInc to Pebble), so any returned
// snapshot is guaranteed to capture a Pebble cut where this incarnation is live.
func (h *PartitionHandle) NewSnapshot() (*PartitionSnapshot, error) {
	h.shared.stateMu.RLock()
	if h.closed {
		h.shared.stateMu.RUnlock()
		return nil, ErrClosed
	}
	if h.shared.hidden {
		h.shared.stateMu.RUnlock()
		return nil, ErrPartitionDeleted
	}
	if err := h.db.acquireOp(); err != nil {
		h.shared.stateMu.RUnlock()
		return nil, err
	}
	pin := h.shared.incPin
	pin.Add(1)
	inc := h.shared.incarnation
	prefix := h.shared.prefix
	upperBound := h.shared.upper
	prefixSlice := h.shared.prefixSlice
	upperSlice := h.shared.upperSlice

	var snap *pebble.Snapshot
	ok := false
	unlocked := false
	defer func() {
		if !unlocked {
			h.shared.stateMu.RUnlock()
		}
		if !ok {
			if snap != nil {
				_ = snap.Close()
			}
			pin.Add(-1)
			h.db.releaseOp()
		}
	}()
	snap = h.db.pebble.NewSnapshot()
	h.shared.stateMu.RUnlock()
	unlocked = true
	ok = true
	return &PartitionSnapshot{
		snap:        snap,
		db:          h.db,
		groupID:     h.groupID,
		partID:      h.partID,
		inc:         inc,
		pin:         pin,
		prefix:      prefix,
		upper:       upperBound,
		prefixSlice: prefixSlice,
		upperSlice:  upperSlice,
	}, nil
}

// ReadMeta reads [0x01][groupID][partID] from this exact snapshot cut.
func (s *PartitionSnapshot) ReadMeta() (PartitionMeta, error) {
	if s.closed.Load() {
		return PartitionMeta{}, ErrClosed
	}
	var kBuf [PartMetaKeyLen]byte
	v, closer, err := s.snap.Get(EncodePartMetaKey(&kBuf, s.groupID, s.partID))
	if errors.Is(err, pebble.ErrNotFound) {
		return PartitionMeta{}, ErrPartitionNotFound
	}
	if err != nil {
		return PartitionMeta{}, err
	}
	m, derr := DecodePartMeta(v)
	cerr := closer.Close()
	if derr != nil {
		return PartitionMeta{}, derr
	}
	if cerr != nil {
		return PartitionMeta{}, cerr
	}
	if m.State == StateDeleted || m.Incarnation != s.inc {
		return PartitionMeta{}, ErrPartitionDeleted
	}
	return m, nil
}

// Get reads logicalKey from this snapshot and returns an owned copy.
func (s *PartitionSnapshot) Get(logicalKey []byte) ([]byte, bool, error) {
	if s.closed.Load() {
		return nil, false, ErrClosed
	}
	ks := physKeyPool.Get().(*physKeyScratch)
	defer physKeyPool.Put(ks)
	physKey := EncodeDataKey(ks.buf[:0], s.prefix, logicalKey)
	v, closer, err := s.snap.Get(physKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	out := make([]byte, len(v))
	copy(out, v)
	if cerr := closer.Close(); cerr != nil {
		return nil, false, cerr
	}
	return out, true, nil
}

// NewIter opens a strictly bounded iterator over this snapshot.
func (s *PartitionSnapshot) NewIter(lowerLogical, upperLogical []byte) (*PartitionIter, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	var lower, upper []byte
	if len(lowerLogical) == 0 && upperLogical == nil && len(s.prefixSlice) == DataPrefixLen && len(s.upperSlice) == DataPrefixLen {
		lower = s.prefixSlice
		upper = s.upperSlice
	} else {
		lower, upper = clampIterBounds(s.prefix, s.upper, lowerLogical, upperLogical)
	}
	it, err := s.snap.NewIter(&pebble.IterOptions{
		LowerBound:   lower,
		UpperBound:   upper,
		UseL6Filters: true,
	})
	if err != nil {
		return nil, err
	}
	dst := &PartitionIter{
		iter:    it,
		db:      s.db,
		pin:     s.pin,
		prefix:  s.prefix,
		ownsPin: false, // snapshot itself owns the pin & op refcount
	}
	dst.seekBuf = dst.seekArr[:0]
	return dst, nil
}

// Close releases the Pebble snapshot and unpins the incarnation (idempotent, panic-safe).
func (s *PartitionSnapshot) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	defer func() {
		s.pin.Add(-1)
		s.db.releaseOp()
	}()
	return s.snap.Close()
}

// HideAndScheduleReclaim logically deletes/hides this partition by writing
// StateDeleted to [0x01][groupID][partID] and enqueueing [0x02][partID][oldInc]
// in one atomic batch, then flushes the DB so the hide survives crashes.
// Physical DeleteRange reclamation happens asynchronously once all open
// snapshots and iterators on oldInc close.
func (h *PartitionHandle) HideAndScheduleReclaim(ctx context.Context) error {
	return h.HideAndScheduleReclaimWithMeta(ctx, 0, 0)
}

// HideAndScheduleReclaimWithMeta atomically hides this partition with
// StateDeleted, records ReclaimedBelowEpoch (if higher than current), optionally
// advances [0x00][groupID] AppliedGroupLSN, enqueues physical DeleteRange
// reclamation, and flushes the DB for crash durability.
func (h *PartitionHandle) HideAndScheduleReclaimWithMeta(ctx context.Context, reclaimedBelowEpoch uint64, groupAppliedLSN uint64) error {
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
		if err := h.db.acquireOp(); err != nil {
			return err
		}
		defer h.db.releaseOp()

		// Live retry after a failed flush: if the caller supplied a higher
		// reclaimedBelowEpoch or groupAppliedLSN, apply a monotonic metadata
		// update batch before flushing so retries never drop higher bounds.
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
		// Another handle or ImportPartition replacement already hid/replaced this incarnation.
		return ErrPartitionDeleted
	}

	if err := h.db.acquireOp(); err != nil {
		return err
	}
	defer h.db.releaseOp()

	// Apply the hide batch under incMu.Lock so OpenPartition, sibling handles,
	// and concurrent Apply / ImportPartition replacement are strictly serialized.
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

		persisted, found, err := h.db.readPartitionMetaUnchecked(h.groupID, h.partID)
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

		b := h.batch
		b.Reset()
		defer b.Reset()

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
		if err := b.Set(EncodePartMetaKey(&mkBuf, h.groupID, h.partID), mv, nil); err != nil {
			return err
		}
		if err := b.Set(rk, encodeReclaimVal(&rvBuf, ReclaimReasonRetired, h.db.clock.Now().UnixNano()), nil); err != nil {
			return err
		}
		var gs *groupLSNState
		if groupAppliedLSN > 0 {
			gs, err = h.db.groupLSNEntry(h.groupID)
			if err != nil {
				return err
			}
			gs.mu.Lock()
			defer gs.mu.Unlock()
			if groupAppliedLSN > gs.lsn.Load() {
				var gkBuf [GroupMetaKeyLen]byte
				var gvBuf [groupMetaValLen]byte
				if err := b.Set(
					EncodeGroupMetaKey(&gkBuf, h.groupID),
					EncodeGroupMeta(&gvBuf, GroupMeta{AppliedGroupLSN: groupAppliedLSN}),
					nil,
				); err != nil {
					return err
				}
			}
		}

		// Mark the shared incarnation state for (partID, oldInc) hidden BEFORE
		// writing [0x02] to Pebble so no new reader can pin oldInc after [0x02]
		// becomes visible. Roll back if applyBatch fails or panics.
		transitioned := h.db.hideIncStateLocked(h.partID, oldInc)
		applied := false
		defer func() {
			if !applied {
				restoreHiddenIncStateLocked(transitioned)
			}
		}()

		if _, err := h.db.applyBatch(b); err != nil {
			return err
		}
		if gs != nil {
			advanceAtomicMax(&gs.lsn, groupAppliedLSN)
		}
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

// applyHideRetryMetaUpdate monotonically raises [0x01].ReclaimedBelowEpoch and
// [0x00][groupID] when HideAndScheduleReclaimWithMeta is retried with higher
// bounds after an earlier flush failure. Caller holds h.shared.applyMu and
// h.db.acquireOp().
func (h *PartitionHandle) applyHideRetryMetaUpdate(reclaimedBelowEpoch uint64, groupAppliedLSN uint64) error {
	h.db.incMu.Lock()
	defer h.db.incMu.Unlock()

	oldInc := h.shared.incarnation
	persisted, found, err := h.db.readPartitionMetaUnchecked(h.groupID, h.partID)
	if err != nil {
		return err
	}

	b := h.batch
	b.Reset()
	defer b.Reset()

	var (
		updatedMeta   PartitionMeta
		wrotePartMeta bool
		syncLiveState *partitionIncState
	)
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
			if err := b.Set(EncodePartMetaKey(&mkBuf, h.groupID, h.partID), mv, nil); err != nil {
				return err
			}
		}
	}

	var gs *groupLSNState
	if groupAppliedLSN > h.hideGroupLSN {
		gs, err = h.db.groupLSNEntry(h.groupID)
		if err != nil {
			return err
		}
		gs.mu.Lock()
		defer gs.mu.Unlock()
		if groupAppliedLSN > gs.lsn.Load() {
			var gkBuf [GroupMetaKeyLen]byte
			var gvBuf [groupMetaValLen]byte
			if err := b.Set(
				EncodeGroupMetaKey(&gkBuf, h.groupID),
				EncodeGroupMeta(&gvBuf, GroupMeta{AppliedGroupLSN: groupAppliedLSN}),
				nil,
			); err != nil {
				return err
			}
		}
	}

	if b.Count() > 0 {
		if _, err := h.db.applyBatch(b); err != nil {
			return err
		}
	}
	if gs != nil {
		advanceAtomicMax(&gs.lsn, groupAppliedLSN)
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

// GroupBatchWriter exposes per-partition writers and metadata updates within
// a single atomic multi-partition batch for one groupID.
type GroupBatchWriter struct {
	writers map[partition.PartitionID]*PartitionWriter
	metas   map[partition.PartitionID]PartitionMeta
	updated map[partition.PartitionID]bool
}

// Partition returns the prefix-isolated PartitionWriter for partID.
func (g *GroupBatchWriter) Partition(partID partition.PartitionID) (*PartitionWriter, error) {
	w, ok := g.writers[partID]
	if !ok {
		return nil, fmt.Errorf("%w: partition %d not in group batch", ErrInvalidGroupBatch, partID)
	}
	return w, nil
}

// SetMeta schedules an updated PartitionMeta for partID in the same atomic batch.
func (g *GroupBatchWriter) SetMeta(partID partition.PartitionID, meta PartitionMeta) error {
	if _, ok := g.writers[partID]; !ok {
		return fmt.Errorf("%w: partition %d not in group batch", ErrInvalidGroupBatch, partID)
	}
	g.metas[partID] = meta
	g.updated[partID] = true
	return nil
}

// ApplyGroupBatch atomically applies mutations across multiple PartitionHandles
// belonging to the same (db, groupID) and updates [0x00][groupID] in ONE Pebble
// batch. Handles are locked in strictly ascending PartitionID order to prevent
// deadlocks under concurrent multi-partition batches.
func (d *DB) ApplyGroupBatch(
	groupID uint32,
	handles []*PartitionHandle,
	groupAppliedLSN uint64,
	fn func(w *GroupBatchWriter) error,
) error {
	if len(handles) == 0 {
		return fmt.Errorf("%w: at least one handle required", ErrInvalidGroupBatch)
	}
	sorted := make([]*PartitionHandle, len(handles))
	copy(sorted, handles)
	slices.SortFunc(sorted, func(a, b *PartitionHandle) int {
		if a.partID < b.partID {
			return -1
		}
		if a.partID > b.partID {
			return 1
		}
		return 0
	})
	for i, h := range sorted {
		if h == nil || h.db != d || h.groupID != groupID {
			return fmt.Errorf("%w: handle does not belong to (db, group=%d)", ErrInvalidGroupBatch, groupID)
		}
		if i > 0 && sorted[i-1].partID == h.partID {
			return fmt.Errorf("%w: duplicate partition %d", ErrInvalidGroupBatch, h.partID)
		}
	}

	if err := d.acquireOp(); err != nil {
		return err
	}
	defer d.releaseOp()

	locked := 0
	defer func() {
		for i := locked - 1; i >= 0; i-- {
			if i == 0 {
				sorted[i].shared.applyMu.Unlock()
			} else {
				sorted[i].shared.applyMu.unlockOrdered()
			}
		}
	}()
	for i, h := range sorted {
		if i == 0 {
			h.shared.applyMu.Lock()
		} else {
			h.shared.applyMu.lockOrdered(sorted[i-1].partID, h.partID)
		}
		locked++
	}

	d.incMu.RLock()
	defer d.incMu.RUnlock()

	b := d.pebble.NewBatch()
	defer func() { _ = b.Close() }()

	gw := &GroupBatchWriter{
		writers: make(map[partition.PartitionID]*PartitionWriter, len(sorted)),
		metas:   make(map[partition.PartitionID]PartitionMeta, len(sorted)),
		updated: make(map[partition.PartitionID]bool, len(sorted)),
	}
	origMetas := make(map[partition.PartitionID]PartitionMeta, len(sorted))
	origIncs := make(map[partition.PartitionID]uint64, len(sorted))
	for _, h := range sorted {
		h.shared.stateMu.RLock()
		if h.closed {
			h.shared.stateMu.RUnlock()
			return ErrClosed
		}
		if h.shared.hidden || h.shared.meta.State == StateDeleted {
			h.shared.stateMu.RUnlock()
			return ErrPartitionDeleted
		}
		if h.shared.meta.State == StateFrozen {
			h.shared.stateMu.RUnlock()
			return ErrPartitionFrozen
		}
		prefix := h.shared.prefix
		upper := h.shared.upper
		meta := h.shared.meta
		inc := h.shared.incarnation
		h.shared.stateMu.RUnlock()

		gw.writers[h.partID] = &PartitionWriter{
			batch:  b,
			prefix: prefix,
			upper:  upper,
		}
		gw.metas[h.partID] = meta
		origMetas[h.partID] = meta
		origIncs[h.partID] = inc
	}

	if fn != nil {
		if err := fn(gw); err != nil {
			return err
		}
	}

	for _, h := range sorted {
		origMeta := origMetas[h.partID]
		origInc := origIncs[h.partID]
		mutated := gw.writers[h.partID].mutated
		explicitMeta := gw.updated[h.partID]

		if !explicitMeta && !mutated && groupAppliedLSN <= origMeta.AppliedGroupLSN {
			continue
		}

		var m PartitionMeta
		if explicitMeta {
			incoming := gw.metas[h.partID]
			if mutated {
				if incoming.AppliedPartitionSeq == 0 {
					if origMeta.AppliedPartitionSeq == math.MaxUint64 {
						return fmt.Errorf("%w: partition %d seq overflow", partition.ErrPartitionSeqOverflow, h.partID)
					}
					incoming.AppliedPartitionSeq = origMeta.AppliedPartitionSeq + 1
				} else if incoming.AppliedPartitionSeq <= origMeta.AppliedPartitionSeq {
					return fmt.Errorf("%w: partition %d AppliedPartitionSeq %d <= %d", partition.ErrNonMonotonicSeq, h.partID, incoming.AppliedPartitionSeq, origMeta.AppliedPartitionSeq)
				}
			}
			var err error
			m, err = mergeApplyMeta(origMeta, origInc, incoming, groupAppliedLSN)
			if err != nil {
				return err
			}
		} else {
			// Stamp PartitionMeta atomically in the same batch as data writes
			// so ExportPartition can never observe a mutation whose PartitionMeta
			// says it has not happened.
			m = origMeta
			m.Version = PartitionMetaVersion
			m.Incarnation = origInc
			if groupAppliedLSN > m.AppliedGroupLSN {
				m.AppliedGroupLSN = groupAppliedLSN
			}
			if mutated {
				if origMeta.AppliedPartitionSeq == math.MaxUint64 {
					return fmt.Errorf("%w: partition %d seq overflow", partition.ErrPartitionSeqOverflow, h.partID)
				}
				m.AppliedPartitionSeq = origMeta.AppliedPartitionSeq + 1
			}
			gw.updated[h.partID] = true
		}

		var mkBuf [PartMetaKeyLen]byte
		var mvBuf [partMetaValLen]byte
		mv, err := EncodePartMeta(&mvBuf, m)
		if err != nil {
			return err
		}
		if err := b.Set(EncodePartMetaKey(&mkBuf, groupID, h.partID), mv, nil); err != nil {
			return err
		}
		gw.metas[h.partID] = m
	}

	var gs *groupLSNState
	if groupAppliedLSN > 0 {
		var err error
		gs, err = d.groupLSNEntry(groupID)
		if err != nil {
			return err
		}
		gs.mu.Lock()
		defer gs.mu.Unlock()
		if groupAppliedLSN > gs.lsn.Load() {
			var gkBuf [GroupMetaKeyLen]byte
			var gvBuf [groupMetaValLen]byte
			if err := b.Set(
				EncodeGroupMetaKey(&gkBuf, groupID),
				EncodeGroupMeta(&gvBuf, GroupMeta{AppliedGroupLSN: groupAppliedLSN}),
				nil,
			); err != nil {
				return err
			}
		}
	}

	if _, err := d.applyBatch(b); err != nil {
		return err
	}
	if gs != nil {
		advanceAtomicMax(&gs.lsn, groupAppliedLSN)
	}

	for _, h := range sorted {
		if gw.updated[h.partID] {
			h.shared.stateMu.Lock()
			h.shared.meta = gw.metas[h.partID]
			h.shared.stateMu.Unlock()
		}
	}
	return nil
}

// GroupPartitionApply describes one partition's mutations and updated
// PartitionMeta to apply atomically inside DB.ApplyGroupOps.
type GroupPartitionApply struct {
	Handle *PartitionHandle
	Fn     func(w *PartitionWriter) error
	Meta   PartitionMeta
}

// ApplyGroupOps atomically applies mutations and PartitionMeta updates across
// multiple PartitionHandles belonging to (d, groupID) and monotonically updates
// [0x00][groupID] in ONE Pebble batch.
//
// Handles are locked in strictly ascending PartitionID order to guarantee
// deadlock freedom across concurrent multi-partition batches, and the batch
// owned by the lowest-PartitionID handle is reused with zero map or batch
// allocations. Any validation or callback error aborts the entire batch without
// mutating Pebble or handle metadata.
func (d *DB) ApplyGroupOps(groupID uint32, groupAppliedLSN uint64, ops []GroupPartitionApply) error {
	if len(ops) == 0 {
		if groupAppliedLSN == 0 {
			return nil
		}
		if err := d.acquireOp(); err != nil {
			return err
		}
		defer d.releaseOp()

		d.incMu.RLock()
		defer d.incMu.RUnlock()

		gs, err := d.groupLSNEntry(groupID)
		if err != nil {
			return err
		}
		gs.mu.Lock()
		defer gs.mu.Unlock()
		if groupAppliedLSN <= gs.lsn.Load() {
			return nil
		}
		b := d.pebble.NewBatch()
		defer func() { _ = b.Close() }()
		var gkBuf [GroupMetaKeyLen]byte
		var gvBuf [groupMetaValLen]byte
		if err := b.Set(
			EncodeGroupMetaKey(&gkBuf, groupID),
			EncodeGroupMeta(&gvBuf, GroupMeta{AppliedGroupLSN: groupAppliedLSN}),
			nil,
		); err != nil {
			return err
		}
		if _, err := d.applyBatch(b); err != nil {
			return err
		}
		advanceAtomicMax(&gs.lsn, groupAppliedLSN)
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
	// Sort indices ascending by PartitionID so applyMu is always acquired in
	// strict canonical ascending PartitionID order (zero AB-BA deadlock).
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

	if err := d.acquireOp(); err != nil {
		return err
	}
	defer d.releaseOp()

	d.incMu.RLock()
	defer d.incMu.RUnlock()

	type groupOpState struct {
		prefix [DataPrefixLen]byte
		upper  [DataPrefixLen]byte
		merged PartitionMeta
	}
	var statesBuf [16]groupOpState
	var states []groupOpState
	if len(order) <= len(statesBuf) {
		states = statesBuf[:len(order)]
	} else {
		states = make([]groupOpState, len(order))
	}

	// Validate every handle and merge metadata before writing anything to the batch.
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
		states[k] = groupOpState{
			prefix: prefix,
			upper:  upper,
			merged: merged,
		}
	}

	b := ops[order[0]].Handle.batch
	b.Reset()
	defer b.Reset()

	w := PartitionWriter{batch: b}
	var mkBuf [PartMetaKeyLen]byte
	var mvBuf [partMetaValLen]byte
	for k, idx := range order {
		op := &ops[idx]
		st := &states[k]
		if op.Fn != nil {
			w.prefix = st.prefix
			w.upper = st.upper
			w.mutated = false
			if err := op.Fn(&w); err != nil {
				return err
			}
		}
		mv, err := EncodePartMeta(&mvBuf, st.merged)
		if err != nil {
			return err
		}
		if err := b.Set(EncodePartMetaKey(&mkBuf, groupID, op.Handle.partID), mv, nil); err != nil {
			return err
		}
	}

	var gs *groupLSNState
	if groupAppliedLSN > 0 {
		var err error
		gs, err = d.groupLSNEntry(groupID)
		if err != nil {
			return err
		}
		gs.mu.Lock()
		defer gs.mu.Unlock()
		if groupAppliedLSN > gs.lsn.Load() {
			var gkBuf [GroupMetaKeyLen]byte
			var gvBuf [groupMetaValLen]byte
			if err := b.Set(
				EncodeGroupMetaKey(&gkBuf, groupID),
				EncodeGroupMeta(&gvBuf, GroupMeta{AppliedGroupLSN: groupAppliedLSN}),
				nil,
			); err != nil {
				return err
			}
		}
	}

	if _, err := d.applyBatch(b); err != nil {
		return err
	}
	if gs != nil {
		advanceAtomicMax(&gs.lsn, groupAppliedLSN)
	}
	for k, idx := range order {
		h := ops[idx].Handle
		h.shared.stateMu.Lock()
		h.shared.meta = states[k].merged
		h.shared.stateMu.Unlock()
	}
	return nil
}

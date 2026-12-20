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
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
)

// PartitionHandle provides concurrency-safe, prefix-isolated access to one
// logical partition (groupID, partID) bound to a specific incarnation inside a DB.
//
// Each PartitionHandle owns its own applyMu and reusable *pebble.Batch so
// sibling partitions apply concurrently without cross-partition head-of-line
// blocking.
type PartitionHandle struct {
	db      *DB
	groupID uint32
	partID  partition.PartitionID

	// applyMu serializes Apply, HideAndScheduleReclaim, and Close on this handle
	// and guards batch, hideApplied, and hideFlushed.
	applyMu     sync.Mutex
	batch       *pebble.Batch
	hideApplied bool
	hideFlushed bool

	// stateMu guards meta, incarnation, prefix, upper, hidden, and closed so
	// concurrent readers do not block on Apply and hide/replace invalidation
	// serializes cleanly against reader incarnation pinning.
	stateMu     sync.RWMutex
	incarnation uint64
	prefix      [DataPrefixLen]byte
	upper       [DataPrefixLen]byte
	meta        PartitionMeta
	hidden      bool
	closed      bool
}

func newPartitionHandle(d *DB, groupID uint32, partID partition.PartitionID, meta PartitionMeta) (*PartitionHandle, error) {
	lower, err := DataLowerBound(partID, meta.Incarnation)
	if err != nil {
		return nil, err
	}
	upper, err := DataUpperBound(partID, meta.Incarnation)
	if err != nil {
		return nil, err
	}
	h := &PartitionHandle{
		db:          d,
		groupID:     groupID,
		partID:      partID,
		batch:       d.pebble.NewBatch(),
		incarnation: meta.Incarnation,
		meta:        meta,
		hidden:      meta.State == StateDeleted,
	}
	copy(h.prefix[:], lower)
	copy(h.upper[:], upper)
	return h, nil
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
	_, applyErr := d.applyBatch(b)
	_ = b.Close()
	if applyErr != nil {
		return nil, applyErr
	}

	h, err := newPartitionHandle(d, groupID, partID, meta)
	if err != nil {
		return nil, err
	}
	d.registerHandleLocked(h)
	return h, nil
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
	h, err := newPartitionHandle(d, groupID, partID, meta)
	if err != nil {
		return nil, err
	}
	d.registerHandleLocked(h)
	return h, nil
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
		h, err := newPartitionHandle(d, groupID, partID, existing)
		if err != nil {
			return nil, err
		}
		d.registerHandleLocked(h)
		return h, nil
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
	_, applyErr := d.applyBatch(b)
	_ = b.Close()
	if applyErr != nil {
		return nil, applyErr
	}

	h, err := newPartitionHandle(d, groupID, partID, meta)
	if err != nil {
		return nil, err
	}
	d.registerHandleLocked(h)
	return h, nil
}

// DB returns the underlying pool DB.
func (h *PartitionHandle) DB() *DB { return h.db }

// GroupID returns the replication group ID bound to this handle.
func (h *PartitionHandle) GroupID() uint32 { return h.groupID }

// PartitionID returns the logical partition ID bound to this handle.
func (h *PartitionHandle) PartitionID() partition.PartitionID { return h.partID }

// Incarnation returns the immutable physical incarnation bound to this handle.
func (h *PartitionHandle) Incarnation() uint64 {
	h.stateMu.RLock()
	inc := h.incarnation
	h.stateMu.RUnlock()
	return inc
}

// Meta returns the handle's latest committed PartitionMeta.
func (h *PartitionHandle) Meta() PartitionMeta {
	h.stateMu.RLock()
	m := h.meta
	h.stateMu.RUnlock()
	return m
}

// Close releases the handle's reusable Pebble batch and unregisters it from the
// DB handle registry. It does NOT hide or delete the partition's data or metadata.
func (h *PartitionHandle) Close() error {
	h.applyMu.Lock()
	defer h.applyMu.Unlock()

	h.db.incMu.Lock()
	h.stateMu.Lock()
	if h.closed {
		h.stateMu.Unlock()
		h.db.incMu.Unlock()
		return nil
	}
	h.closed = true
	h.stateMu.Unlock()
	h.db.unregisterHandleLocked(h)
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
	batch  *pebble.Batch
	prefix [DataPrefixLen]byte
	upper  [DataPrefixLen]byte
	keyBuf []byte
	endBuf []byte
}

// Set writes logicalKey -> val under this partition incarnation's prefix.
func (w *PartitionWriter) Set(logicalKey, val []byte) error {
	w.keyBuf = EncodeDataKey(w.keyBuf[:0], w.prefix, logicalKey)
	return w.batch.Set(w.keyBuf, val, nil)
}

// Delete deletes logicalKey under this partition incarnation's prefix.
func (w *PartitionWriter) Delete(logicalKey []byte) error {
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
	return w.batch.DeleteRange(w.keyBuf, end, nil)
}

// Apply atomically applies data mutations from fn under this partition's
// prefix, updates [0x01][groupID][partID] with meta, and (when
// groupAppliedLSN > 0) updates [0x00][groupID] in a single Pebble batch.
func (h *PartitionHandle) Apply(fn func(w *PartitionWriter) error, meta PartitionMeta, groupAppliedLSN uint64) error {
	h.applyMu.Lock()
	defer h.applyMu.Unlock()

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

	h.stateMu.RLock()
	if h.closed {
		h.stateMu.RUnlock()
		return ErrClosed
	}
	if h.hidden {
		h.stateMu.RUnlock()
		return ErrPartitionDeleted
	}
	inc := h.incarnation
	prefix := h.prefix
	upper := h.upper
	curState := h.meta.State
	h.stateMu.RUnlock()

	if meta.Version == 0 {
		meta.Version = PartitionMetaVersion
	}
	if meta.State == 0 {
		meta.State = curState
	}
	if meta.State == StateDeleted {
		return fmt.Errorf("%w: use HideAndScheduleReclaim to delete a partition", ErrInvalidMeta)
	}
	if meta.Incarnation == 0 {
		meta.Incarnation = inc
	}
	if meta.Incarnation != inc {
		return fmt.Errorf("%w: handle inc=%d meta inc=%d", ErrIncarnationMismatch, inc, meta.Incarnation)
	}
	if groupAppliedLSN > 0 && meta.AppliedGroupLSN == 0 {
		meta.AppliedGroupLSN = groupAppliedLSN
	}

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

	if groupAppliedLSN > 0 {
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

	if _, err := h.db.applyBatch(b); err != nil {
		return err
	}

	h.stateMu.Lock()
	h.meta = meta
	h.stateMu.Unlock()
	return nil
}

// acquirePinnedRead checks handle liveness and pins (partID, inc) + DB op
// atomically under h.stateMu.RLock so HideAndScheduleReclaim / replacement +
// RunReclaimOnce cannot reclaim the incarnation before the caller finishes.
func (h *PartitionHandle) acquirePinnedRead() (prefix, upper [DataPrefixLen]byte, inc uint64, err error) {
	h.stateMu.RLock()
	if h.closed {
		h.stateMu.RUnlock()
		return prefix, upper, 0, ErrClosed
	}
	if h.hidden {
		h.stateMu.RUnlock()
		return prefix, upper, 0, ErrPartitionDeleted
	}
	inc = h.incarnation
	prefix = h.prefix
	upper = h.upper
	if err := h.db.acquireOp(); err != nil {
		h.stateMu.RUnlock()
		return prefix, upper, 0, err
	}
	h.db.pinIncarnation(h.partID, inc)
	h.stateMu.RUnlock()
	return prefix, upper, inc, nil
}

// Get reads logicalKey from this partition and returns an owned copy of its
// value. Returns (nil, false, nil) if the key does not exist.
func (h *PartitionHandle) Get(logicalKey []byte) ([]byte, bool, error) {
	prefix, _, inc, err := h.acquirePinnedRead()
	if err != nil {
		return nil, false, err
	}
	defer h.db.releaseOp()
	defer h.db.unpinIncarnation(h.partID, inc)

	var stackBuf [DataPrefixLen + 64]byte
	physKey := EncodeDataKey(stackBuf[:0], prefix, logicalKey)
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

type pinnedCloser struct {
	closed atomic.Bool
	closer io.Closer
	db     *DB
	partID partition.PartitionID
	inc    uint64
}

func (c *pinnedCloser) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	defer func() {
		c.db.unpinIncarnation(c.partID, c.inc)
		c.db.releaseOp()
	}()
	return c.closer.Close()
}

// GetPinned reads logicalKey without copying the value slice. The returned
// slice is 3-index bounded (cap == len) and valid until closer.Close() is called.
func (h *PartitionHandle) GetPinned(logicalKey []byte) ([]byte, io.Closer, bool, error) {
	prefix, _, inc, err := h.acquirePinnedRead()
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
			h.db.unpinIncarnation(h.partID, inc)
			h.db.releaseOp()
		}
	}()

	var stackBuf [DataPrefixLen + 64]byte
	physKey := EncodeDataKey(stackBuf[:0], prefix, logicalKey)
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
		partID: h.partID,
		inc:    inc,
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
	partID  partition.PartitionID
	inc     uint64
	prefix  [DataPrefixLen]byte
	seekBuf []byte
	ownsPin bool
	closed  atomic.Bool
}

// NewIter opens a strictly bounded iterator over [lowerLogical, upperLogical).
// Passing nil bounds iterates over the full partition incarnation [P, nextPrefix(P));
// Pebble never receives nil bounds.
func (h *PartitionHandle) NewIter(lowerLogical, upperLogical []byte) (*PartitionIter, error) {
	prefix, upperBound, inc, err := h.acquirePinnedRead()
	if err != nil {
		return nil, err
	}
	ok := false
	var it *pebble.Iterator
	defer func() {
		if !ok {
			if it != nil {
				_ = it.Close()
			}
			h.db.unpinIncarnation(h.partID, inc)
			h.db.releaseOp()
		}
	}()

	lower, upper := clampIterBounds(prefix, upperBound, lowerLogical, upperLogical)
	it, err = h.db.pebble.NewIter(&pebble.IterOptions{
		LowerBound:   lower,
		UpperBound:   upper,
		UseL6Filters: true,
	})
	if err != nil {
		return nil, err
	}
	ok = true
	return &PartitionIter{
		iter:    it,
		db:      h.db,
		partID:  h.partID,
		inc:     inc,
		prefix:  prefix,
		ownsPin: true,
	}, nil
}

func (it *PartitionIter) First() bool { return it.iter.First() }
func (it *PartitionIter) Last() bool  { return it.iter.Last() }
func (it *PartitionIter) Next() bool  { return it.iter.Next() }
func (it *PartitionIter) Prev() bool  { return it.iter.Prev() }
func (it *PartitionIter) Valid() bool { return it.iter.Valid() }
func (it *PartitionIter) Error() error {
	return it.iter.Error()
}

func (it *PartitionIter) SeekGE(logicalKey []byte) bool {
	it.seekBuf = EncodeDataKey(it.seekBuf[:0], it.prefix, logicalKey)
	return it.iter.SeekGE(it.seekBuf)
}

func (it *PartitionIter) SeekLT(logicalKey []byte) bool {
	it.seekBuf = EncodeDataKey(it.seekBuf[:0], it.prefix, logicalKey)
	return it.iter.SeekLT(it.seekBuf)
}

func (it *PartitionIter) SeekPrefixGE(logicalKey []byte) bool {
	it.seekBuf = EncodeDataKey(it.seekBuf[:0], it.prefix, logicalKey)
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
			it.db.unpinIncarnation(it.partID, it.inc)
			it.db.releaseOp()
		}()
	}
	return it.iter.Close()
}

// PartitionSnapshot holds a consistent Pebble snapshot pinned to one partition
// incarnation. Callers must call Close() when done.
type PartitionSnapshot struct {
	snap    *pebble.Snapshot
	db      *DB
	groupID uint32
	partID  partition.PartitionID
	inc     uint64
	prefix  [DataPrefixLen]byte
	upper   [DataPrefixLen]byte
	closed  atomic.Bool
}

// NewSnapshot opens a consistent snapshot pinned to this partition incarnation.
func (h *PartitionHandle) NewSnapshot() (*PartitionSnapshot, error) {
	prefix, upperBound, inc, err := h.acquirePinnedRead()
	if err != nil {
		return nil, err
	}
	var snap *pebble.Snapshot
	ok := false
	defer func() {
		if !ok {
			if snap != nil {
				_ = snap.Close()
			}
			h.db.unpinIncarnation(h.partID, inc)
			h.db.releaseOp()
		}
	}()
	snap = h.db.pebble.NewSnapshot()
	ok = true
	return &PartitionSnapshot{
		snap:    snap,
		db:      h.db,
		groupID: h.groupID,
		partID:  h.partID,
		inc:     inc,
		prefix:  prefix,
		upper:   upperBound,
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
	return m, nil
}

// Get reads logicalKey from this snapshot and returns an owned copy.
func (s *PartitionSnapshot) Get(logicalKey []byte) ([]byte, bool, error) {
	if s.closed.Load() {
		return nil, false, ErrClosed
	}
	var stackBuf [DataPrefixLen + 64]byte
	physKey := EncodeDataKey(stackBuf[:0], s.prefix, logicalKey)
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
	lower, upper := clampIterBounds(s.prefix, s.upper, lowerLogical, upperLogical)
	it, err := s.snap.NewIter(&pebble.IterOptions{
		LowerBound:   lower,
		UpperBound:   upper,
		UseL6Filters: true,
	})
	if err != nil {
		return nil, err
	}
	return &PartitionIter{
		iter:    it,
		db:      s.db,
		partID:  s.partID,
		inc:     s.inc,
		prefix:  s.prefix,
		ownsPin: false, // snapshot itself owns the pin & snapWG entry
	}, nil
}

// Close releases the Pebble snapshot and unpins the incarnation (idempotent, panic-safe).
func (s *PartitionSnapshot) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	defer func() {
		s.db.unpinIncarnation(s.partID, s.inc)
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
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	start := h.db.clock.MonoNow()

	h.applyMu.Lock()
	defer h.applyMu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}

	h.stateMu.RLock()
	isClosed := h.closed
	isHidden := h.hidden
	h.stateMu.RUnlock()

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

		h.stateMu.RLock()
		if h.closed {
			h.stateMu.RUnlock()
			return ErrClosed
		}
		if h.hidden {
			h.stateMu.RUnlock()
			return ErrPartitionDeleted
		}
		oldInc := h.incarnation
		deletedMeta := h.meta
		h.stateMu.RUnlock()

		persisted, found, err := h.db.readPartitionMetaUnchecked(h.groupID, h.partID)
		if err != nil {
			return err
		}
		if !found || persisted.State == StateDeleted {
			h.db.hideRegisteredHandlesLocked(h.partID, oldInc)
			h.stateMu.Lock()
			h.hidden = true
			h.stateMu.Unlock()
			return ErrPartitionDeleted
		}
		if persisted.Incarnation != oldInc {
			h.db.hideRegisteredHandlesLocked(h.partID, oldInc)
			h.stateMu.Lock()
			h.hidden = true
			h.stateMu.Unlock()
			return fmt.Errorf("%w: handle inc=%d persisted inc=%d", ErrIncarnationMismatch, oldInc, persisted.Incarnation)
		}

		deletedMeta.Version = PartitionMetaVersion
		deletedMeta.State = StateDeleted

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

		// Mark all registered handles for (partID, oldInc) hidden BEFORE
		// writing [0x02] to Pebble so no new reader can pin oldInc after [0x02]
		// becomes visible. Roll back if applyBatch fails or panics.
		transitioned := h.db.hideRegisteredHandlesLocked(h.partID, oldInc)
		applied := false
		defer func() {
			if !applied {
				restoreHiddenHandlesLocked(transitioned)
			}
		}()

		if _, err := h.db.applyBatch(b); err != nil {
			return err
		}
		applied = true
		h.stateMu.Lock()
		h.hidden = true
		h.meta = deletedMeta
		h.stateMu.Unlock()
		h.hideApplied = true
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

	for _, h := range sorted {
		h.applyMu.Lock()
	}
	defer func() {
		for i := len(sorted) - 1; i >= 0; i-- {
			sorted[i].applyMu.Unlock()
		}
	}()

	d.incMu.RLock()
	defer d.incMu.RUnlock()

	b := d.pebble.NewBatch()
	defer func() { _ = b.Close() }()

	gw := &GroupBatchWriter{
		writers: make(map[partition.PartitionID]*PartitionWriter, len(sorted)),
		metas:   make(map[partition.PartitionID]PartitionMeta, len(sorted)),
		updated: make(map[partition.PartitionID]bool, len(sorted)),
	}
	origStates := make(map[partition.PartitionID]PartitionState, len(sorted))
	origIncs := make(map[partition.PartitionID]uint64, len(sorted))
	for _, h := range sorted {
		h.stateMu.RLock()
		if h.closed {
			h.stateMu.RUnlock()
			return ErrClosed
		}
		if h.hidden {
			h.stateMu.RUnlock()
			return ErrPartitionDeleted
		}
		prefix := h.prefix
		upper := h.upper
		meta := h.meta
		inc := h.incarnation
		h.stateMu.RUnlock()

		gw.writers[h.partID] = &PartitionWriter{
			batch:  b,
			prefix: prefix,
			upper:  upper,
		}
		gw.metas[h.partID] = meta
		origStates[h.partID] = meta.State
		origIncs[h.partID] = inc
	}

	if fn != nil {
		if err := fn(gw); err != nil {
			return err
		}
	}

	for _, h := range sorted {
		if !gw.updated[h.partID] {
			continue
		}
		m := gw.metas[h.partID]
		if m.Version == 0 {
			m.Version = PartitionMetaVersion
		}
		if m.State == 0 {
			m.State = origStates[h.partID]
		}
		if m.State == StateDeleted {
			return fmt.Errorf("%w: cannot set StateDeleted in group batch", ErrInvalidMeta)
		}
		if m.Incarnation == 0 {
			m.Incarnation = origIncs[h.partID]
		}
		if m.Incarnation != origIncs[h.partID] {
			return fmt.Errorf("%w: handle inc=%d meta inc=%d", ErrIncarnationMismatch, origIncs[h.partID], m.Incarnation)
		}
		if groupAppliedLSN > 0 && m.AppliedGroupLSN == 0 {
			m.AppliedGroupLSN = groupAppliedLSN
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

	if groupAppliedLSN > 0 {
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

	if _, err := d.applyBatch(b); err != nil {
		return err
	}

	for _, h := range sorted {
		if gw.updated[h.partID] {
			h.stateMu.Lock()
			h.meta = gw.metas[h.partID]
			h.stateMu.Unlock()
		}
	}
	return nil
}

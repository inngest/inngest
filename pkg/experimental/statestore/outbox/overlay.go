package outbox

import (
	"bytes"
	"fmt"

	"github.com/tidwall/btree"
)

type overlayOpKind uint8

const (
	overlayOpSet overlayOpKind = iota + 1
	overlayOpDel
	overlayOpDelRange
)

type overlayOp struct {
	kind overlayOpKind
	key  []byte
	end  []byte
	val  []byte
}

type overlayPoint struct {
	deleted bool
	val     []byte
}

type overlayRange struct {
	start []byte
	end   []byte // nil means unbounded upper
}

func (r overlayRange) contains(key []byte) bool {
	if bytes.Compare(key, r.start) < 0 {
		return false
	}
	if r.end != nil && bytes.Compare(key, r.end) >= 0 {
		return false
	}
	return true
}

func coveredByRanges(ranges []overlayRange, key []byte) bool {
	for _, r := range ranges {
		if r.contains(key) {
			return true
		}
	}
	return false
}

// Overlay provides read-your-own-writes (RYOW) semantics over a base
// PartitionReader and a target BatchWriter, implementing Txn directly.
//
// Point mutations are indexed in an ordered copy-on-write B-tree so ScanRange,
// ScanPrefix, and ScanKeys run in O(log N + k) time even when an Overlay lives
// across many records in a DeferEngineApply staging window, and every scan
// operates on an O(1) point-in-time snapshot unaffected by mutations made
// inside the scan callback.
//
// Writes staged via Set, Delete, and DeleteRange are immediately visible
// through Get, ScanPrefix, ScanRange, and ScanKeys, and are replayed into dst
// upon Flush. Trace events emitted against Overlay are buffered until Flush
// and dropped on Discard.
//
// Overlay is not safe for concurrent use by multiple goroutines.
type Overlay struct {
	base    PartitionReader
	dst     BatchWriter
	ops     []overlayOp
	point   *btree.Map[string, overlayPoint]
	ranges  []overlayRange
	onFlush []func()
}

// NewOverlay creates an RYOW Overlay reading through base and buffering writes
// for dst. To layer per-record atomic staging over a multi-record deferred
// staging window, pass the persistent staging Overlay as base and
// MultiBatchWriter(walWriter, staged) as dst.
func NewOverlay(base PartitionReader, dst BatchWriter) *Overlay {
	return &Overlay{
		base:  base,
		dst:   dst,
		point: btree.NewMap[string, overlayPoint](32),
	}
}

func (o *Overlay) ensureTree() {
	if o.point == nil {
		o.point = btree.NewMap[string, overlayPoint](32)
	}
}

// DeferOnFlush registers fn to execute only after Flush succeeds and clears
// the overlay buffer. Registered callbacks are dropped on Discard. Used by
// trace wrappers (outbox and idem) so trace events never leak on rolled-back
// batches.
func (o *Overlay) DeferOnFlush(fn func()) {
	if fn != nil {
		o.onFlush = append(o.onFlush, fn)
	}
}

// Set buffers a key/value write in the overlay.
func (o *Overlay) Set(logicalKey, value []byte) error {
	kc := make([]byte, len(logicalKey))
	copy(kc, logicalKey)
	var vc []byte
	if value != nil {
		vc = make([]byte, len(value))
		copy(vc, value)
	}
	o.ops = append(o.ops, overlayOp{kind: overlayOpSet, key: kc, val: vc})
	o.ensureTree()
	o.point.Set(string(kc), overlayPoint{deleted: false, val: vc})
	return nil
}

// Delete buffers a point deletion in the overlay.
func (o *Overlay) Delete(logicalKey []byte) error {
	kc := make([]byte, len(logicalKey))
	copy(kc, logicalKey)
	o.ops = append(o.ops, overlayOp{kind: overlayOpDel, key: kc})
	o.ensureTree()
	o.point.Set(string(kc), overlayPoint{deleted: true})
	return nil
}

// DeleteRange buffers a half-open range deletion [startLogical, endLogical) in
// the overlay. A nil endLogical deletes through the end of the keyspace.
func (o *Overlay) DeleteRange(startLogical, endLogical []byte) error {
	if endLogical != nil {
		cmp := bytes.Compare(startLogical, endLogical)
		if cmp > 0 {
			return fmt.Errorf("%w: DeleteRange start > end", ErrInvalidIntent)
		}
		if cmp == 0 {
			return nil
		}
	}
	sc := make([]byte, len(startLogical))
	copy(sc, startLogical)
	var ec []byte
	if endLogical != nil {
		ec = make([]byte, len(endLogical))
		copy(ec, endLogical)
	}
	o.ops = append(o.ops, overlayOp{kind: overlayOpDelRange, key: sc, end: ec})

	rng := overlayRange{start: sc, end: ec}
	// Remove any prior point entries covered by [sc, ec) using an O(log N + k)
	// range walk so o.point only contains mutations issued after this DeleteRange.
	if o.point != nil && o.point.Len() > 0 {
		var covered []string
		o.point.Ascend(string(sc), func(k string, _ overlayPoint) bool {
			if ec != nil && k >= string(ec) {
				return false
			}
			covered = append(covered, k)
			return true
		})
		for _, k := range covered {
			o.point.Delete(k)
		}
	}
	o.ranges = append(o.ranges, rng)
	return nil
}

func (o *Overlay) coveredByRange(key []byte) bool {
	return coveredByRanges(o.ranges, key)
}

// Get returns the value for logicalKey reflecting all buffered writes on top
// of base. The returned slice is an owned copy.
func (o *Overlay) Get(logicalKey []byte) ([]byte, bool, error) {
	if o.point != nil {
		if p, ok := o.point.Get(string(logicalKey)); ok {
			if p.deleted {
				return nil, false, nil
			}
			out := make([]byte, len(p.val))
			copy(out, p.val)
			return out, true, nil
		}
	}
	if o.coveredByRange(logicalKey) {
		return nil, false, nil
	}
	if o.base == nil {
		return nil, false, nil
	}
	return o.base.Get(logicalKey)
}

// ScanPrefix visits all visible keys starting with prefix in ascending order.
func (o *Overlay) ScanPrefix(prefix []byte, fn func(key, val []byte) error) error {
	return o.ScanRange(prefix, prefixUpperBound(prefix), fn)
}

func (o *Overlay) snapshotForScan() (*btree.Map[string, overlayPoint], []overlayRange) {
	var snap *btree.Map[string, overlayPoint]
	if o.point != nil && o.point.Len() > 0 {
		snap = o.point.Copy()
	}
	var ranges []overlayRange
	if len(o.ranges) > 0 {
		ranges = make([]overlayRange, len(o.ranges))
		copy(ranges, o.ranges)
	}
	return snap, ranges
}

// ScanRange visits all visible key/value pairs in [start, end) in strictly
// ascending order, merging an O(1) point-in-time snapshot of buffered writes
// on top of base in O(log N + k) time so mutations made inside fn never
// corrupt or panic the active scan.
func (o *Overlay) ScanRange(start, end []byte, fn func(key, val []byte) error) error {
	if fn == nil {
		return fmt.Errorf("%w: nil scan callback", ErrInvalidIntent)
	}
	if end != nil && bytes.Compare(start, end) >= 0 {
		return nil
	}
	snap, ranges := o.snapshotForScan()
	var it btree.MapIter[string, overlayPoint]
	hasOv := false
	hasEnd := end != nil
	endStr := string(end)
	if snap != nil {
		it = snap.Iter()
		hasOv = it.Seek(string(start))
		if hasOv && hasEnd && it.Key() >= endStr {
			hasOv = false
		}
	}
	nextOv := func() {
		hasOv = it.Next()
		if hasOv && hasEnd && it.Key() >= endStr {
			hasOv = false
		}
	}

	if o.base != nil {
		err := o.base.ScanRange(start, end, func(bk, bv []byte) error {
			bkStr := string(bk)
			for hasOv && it.Key() < bkStr {
				if p := it.Value(); !p.deleted {
					if cbErr := fn([]byte(it.Key()), p.val); cbErr != nil {
						return cbErr
					}
				}
				nextOv()
			}
			if hasOv && it.Key() == bkStr {
				p := it.Value()
				nextOv()
				if !p.deleted {
					return fn(bk, p.val)
				}
				return nil
			}
			if coveredByRanges(ranges, bk) {
				return nil
			}
			return fn(bk, bv)
		})
		if err != nil {
			return err
		}
	}

	for hasOv {
		if p := it.Value(); !p.deleted {
			if cbErr := fn([]byte(it.Key()), p.val); cbErr != nil {
				return cbErr
			}
		}
		nextOv()
	}
	return nil
}

// ScanKeys visits all visible keys in [start, end) in strictly ascending order
// without reading base values, using an O(1) point-in-time snapshot of
// buffered writes in O(log N + k) time so mutations made inside fn never
// corrupt or panic the active scan.
func (o *Overlay) ScanKeys(start, end []byte, fn func(key []byte) error) error {
	if fn == nil {
		return fmt.Errorf("%w: nil scan callback", ErrInvalidIntent)
	}
	if end != nil && bytes.Compare(start, end) >= 0 {
		return nil
	}
	snap, ranges := o.snapshotForScan()
	var it btree.MapIter[string, overlayPoint]
	hasOv := false
	hasEnd := end != nil
	endStr := string(end)
	if snap != nil {
		it = snap.Iter()
		hasOv = it.Seek(string(start))
		if hasOv && hasEnd && it.Key() >= endStr {
			hasOv = false
		}
	}
	nextOv := func() {
		hasOv = it.Next()
		if hasOv && hasEnd && it.Key() >= endStr {
			hasOv = false
		}
	}

	if o.base != nil {
		err := o.base.ScanKeys(start, end, func(bk []byte) error {
			bkStr := string(bk)
			for hasOv && it.Key() < bkStr {
				if !it.Value().deleted {
					if cbErr := fn([]byte(it.Key())); cbErr != nil {
						return cbErr
					}
				}
				nextOv()
			}
			if hasOv && it.Key() == bkStr {
				del := it.Value().deleted
				nextOv()
				if !del {
					return fn(bk)
				}
				return nil
			}
			if coveredByRanges(ranges, bk) {
				return nil
			}
			return fn(bk)
		})
		if err != nil {
			return err
		}
	}

	for hasOv {
		if !it.Value().deleted {
			if cbErr := fn([]byte(it.Key())); cbErr != nil {
				return cbErr
			}
		}
		nextOv()
	}
	return nil
}

func replayOverlayOps(dst BatchWriter, ops []overlayOp) error {
	for _, op := range ops {
		switch op.kind {
		case overlayOpSet:
			if err := dst.Set(op.key, op.val); err != nil {
				return err
			}
		case overlayOpDel:
			if err := dst.Delete(op.key); err != nil {
				return err
			}
		case overlayOpDelRange:
			if err := dst.DeleteRange(op.key, op.end); err != nil {
				return err
			}
		}
	}
	return nil
}

// Flush replays all buffered writes in call order into dst, clears the overlay
// buffer, and invokes any deferred trace callbacks.
//
// When dst is a MultiBatchWriter (for example MultiBatchWriter(walWriter,
// stagedOverlay) under DeferEngineApply), all buffered ops are replayed
// sequentially per child writer rather than interleaved op-by-op so a failure
// in an earlier fallible writer (walWriter) never partially mutates a later
// persistent staging overlay. Callers must place fallible writers before
// persistent in-memory staging overlays in MultiBatchWriter.
func (o *Overlay) Flush() error {
	if o.dst == nil {
		return fmt.Errorf("%w: nil destination batch writer", ErrInvalidIntent)
	}
	rawDst := unwrapBatchWriter(o.dst)
	if rawDst == nil {
		return fmt.Errorf("%w: nil destination batch writer", ErrInvalidIntent)
	}
	if mw, ok := rawDst.(*multiBatchWriter); ok {
		for _, child := range mw.writers {
			rawChild := unwrapBatchWriter(child)
			if rawChild == nil {
				return fmt.Errorf("%w: nil destination batch writer", ErrInvalidIntent)
			}
			if err := replayOverlayOps(rawChild, o.ops); err != nil {
				return err
			}
		}
	} else {
		if err := replayOverlayOps(rawDst, o.ops); err != nil {
			return err
		}
	}
	var callbacks []func()
	if len(o.onFlush) > 0 {
		callbacks = make([]func(), len(o.onFlush))
		copy(callbacks, o.onFlush)
	}
	o.Discard()
	for _, fn := range callbacks {
		fn()
	}
	return nil
}

// Discard drops all buffered writes and deferred flush callbacks without
// writing anything to dst.
func (o *Overlay) Discard() {
	o.ops = o.ops[:0]
	if o.point != nil {
		o.point.Clear()
	}
	o.ranges = o.ranges[:0]
	o.onFlush = o.onFlush[:0]
}

type multiBatchWriter struct {
	writers []BatchWriter
}

// MultiBatchWriter fans out every Set, Delete, and DeleteRange to each non-nil
// writer in order. Useful under DeferEngineApply to flush an atomic per-record
// Overlay simultaneously into a WAL record collector and a persistent
// cross-record staging Overlay.
func MultiBatchWriter(writers ...BatchWriter) BatchWriter {
	var filtered []BatchWriter
	for _, w := range writers {
		if w != nil {
			filtered = append(filtered, w)
		}
	}
	if len(filtered) == 1 {
		return filtered[0]
	}
	return &multiBatchWriter{writers: filtered}
}

func (m *multiBatchWriter) Set(logicalKey, value []byte) error {
	for _, w := range m.writers {
		if err := w.Set(logicalKey, value); err != nil {
			return err
		}
	}
	return nil
}

func (m *multiBatchWriter) Delete(logicalKey []byte) error {
	for _, w := range m.writers {
		if err := w.Delete(logicalKey); err != nil {
			return err
		}
	}
	return nil
}

func (m *multiBatchWriter) DeleteRange(startLogical, endLogical []byte) error {
	for _, w := range m.writers {
		if err := w.DeleteRange(startLogical, endLogical); err != nil {
			return err
		}
	}
	return nil
}

package outbox

import (
	"bytes"
	"fmt"
	"sort"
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

// Overlay provides read-your-own-writes (RYOW) semantics over a base
// PartitionReader and a target BatchWriter. Writes staged via Set, Delete, and
// DeleteRange are immediately visible through Get, ScanPrefix, ScanRange, and
// ScanKeys, and are only replayed into dst upon Flush. Trace events emitted by
// outbox helpers against Overlay are likewise buffered until Flush and dropped
// on Discard.
//
// Overlay is not safe for concurrent use by multiple goroutines.
type Overlay struct {
	base   PartitionReader
	dst    BatchWriter
	ops    []overlayOp
	point  map[string]overlayPoint
	ranges []overlayRange
	traces []TraceEvent
}

// NewOverlay creates an RYOW Overlay reading through base and buffering writes
// for dst.
func NewOverlay(base PartitionReader, dst BatchWriter) *Overlay {
	return &Overlay{
		base:  base,
		dst:   dst,
		point: make(map[string]overlayPoint),
	}
}

func (o *Overlay) bufferTrace(ev TraceEvent) {
	o.traces = append(o.traces, ev)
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
	if o.point == nil {
		o.point = make(map[string]overlayPoint)
	}
	o.point[string(kc)] = overlayPoint{deleted: false, val: vc}
	return nil
}

// Delete buffers a point deletion in the overlay.
func (o *Overlay) Delete(logicalKey []byte) error {
	kc := make([]byte, len(logicalKey))
	copy(kc, logicalKey)
	o.ops = append(o.ops, overlayOp{kind: overlayOpDel, key: kc})
	if o.point == nil {
		o.point = make(map[string]overlayPoint)
	}
	o.point[string(kc)] = overlayPoint{deleted: true}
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
	// Remove any prior point entries covered by [sc, ec) so that point always
	// reflects only writes occurring after any covering DeleteRange.
	for k := range o.point {
		if rng.contains([]byte(k)) {
			delete(o.point, k)
		}
	}
	o.ranges = append(o.ranges, rng)
	return nil
}

func coveredByRanges(ranges []overlayRange, key []byte) bool {
	for _, r := range ranges {
		if r.contains(key) {
			return true
		}
	}
	return false
}

func (o *Overlay) coveredByRange(key []byte) bool {
	return coveredByRanges(o.ranges, key)
}

// Get returns the value for logicalKey reflecting all buffered writes on top
// of base. The returned slice is an owned copy.
func (o *Overlay) Get(logicalKey []byte) ([]byte, bool, error) {
	if p, ok := o.point[string(logicalKey)]; ok {
		if p.deleted {
			return nil, false, nil
		}
		out := make([]byte, len(p.val))
		copy(out, p.val)
		return out, true, nil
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

type livePointEntry struct {
	key []byte
	val []byte
}

func (o *Overlay) snapshotForScan(start, end []byte) (live []livePointEntry, deleted map[string]struct{}, ranges []overlayRange) {
	if len(o.point) > 0 {
		for k, p := range o.point {
			kb := []byte(k)
			if len(start) > 0 && bytes.Compare(kb, start) < 0 {
				continue
			}
			if end != nil && bytes.Compare(kb, end) >= 0 {
				continue
			}
			if p.deleted {
				if deleted == nil {
					deleted = make(map[string]struct{})
				}
				deleted[k] = struct{}{}
				continue
			}
			live = append(live, livePointEntry{key: kb, val: p.val})
		}
		sort.Slice(live, func(i, j int) bool {
			return bytes.Compare(live[i].key, live[j].key) < 0
		})
	}
	if len(o.ranges) > 0 {
		ranges = make([]overlayRange, len(o.ranges))
		copy(ranges, o.ranges)
	}
	return live, deleted, ranges
}

// ScanRange visits all visible key/value pairs in [start, end) in strictly
// ascending order, merging a point-in-time snapshot of buffered writes on top
// of base so mutations made inside fn never corrupt or panic the active scan.
func (o *Overlay) ScanRange(start, end []byte, fn func(key, val []byte) error) error {
	if fn == nil {
		return fmt.Errorf("%w: nil scan callback", ErrInvalidIntent)
	}
	if end != nil && bytes.Compare(start, end) >= 0 {
		return nil
	}
	live, deleted, ranges := o.snapshotForScan(start, end)
	idx := 0

	if o.base != nil {
		err := o.base.ScanRange(start, end, func(bk, bv []byte) error {
			for idx < len(live) && bytes.Compare(live[idx].key, bk) < 0 {
				if cbErr := fn(live[idx].key, live[idx].val); cbErr != nil {
					return cbErr
				}
				idx++
			}
			if idx < len(live) && bytes.Equal(live[idx].key, bk) {
				if cbErr := fn(live[idx].key, live[idx].val); cbErr != nil {
					return cbErr
				}
				idx++
				return nil
			}
			if deleted != nil {
				if _, isDel := deleted[string(bk)]; isDel {
					return nil
				}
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

	for idx < len(live) {
		if cbErr := fn(live[idx].key, live[idx].val); cbErr != nil {
			return cbErr
		}
		idx++
	}
	return nil
}

// ScanKeys visits all visible keys in [start, end) in strictly ascending order
// without reading base values, using a point-in-time snapshot of buffered
// overlay writes so mutations made inside fn never corrupt or panic the scan.
func (o *Overlay) ScanKeys(start, end []byte, fn func(key []byte) error) error {
	if fn == nil {
		return fmt.Errorf("%w: nil scan callback", ErrInvalidIntent)
	}
	if end != nil && bytes.Compare(start, end) >= 0 {
		return nil
	}
	live, deleted, ranges := o.snapshotForScan(start, end)
	idx := 0

	if o.base != nil {
		err := o.base.ScanKeys(start, end, func(bk []byte) error {
			for idx < len(live) && bytes.Compare(live[idx].key, bk) < 0 {
				if cbErr := fn(live[idx].key); cbErr != nil {
					return cbErr
				}
				idx++
			}
			if idx < len(live) && bytes.Equal(live[idx].key, bk) {
				if cbErr := fn(live[idx].key); cbErr != nil {
					return cbErr
				}
				idx++
				return nil
			}
			if deleted != nil {
				if _, isDel := deleted[string(bk)]; isDel {
					return nil
				}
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

	for idx < len(live) {
		if cbErr := fn(live[idx].key); cbErr != nil {
			return cbErr
		}
		idx++
	}
	return nil
}

// Flush replays all buffered writes in call order into dst, clears the overlay
// buffer, and emits any buffered trace events to dst's TraceSink.
func (o *Overlay) Flush() error {
	if o.dst == nil {
		return fmt.Errorf("%w: nil destination batch writer", ErrInvalidIntent)
	}
	rawDst := unwrapBatchWriter(o.dst)
	for _, op := range o.ops {
		switch op.kind {
		case overlayOpSet:
			if err := rawDst.Set(op.key, op.val); err != nil {
				return err
			}
		case overlayOpDel:
			if err := rawDst.Delete(op.key); err != nil {
				return err
			}
		case overlayOpDelRange:
			if err := rawDst.DeleteRange(op.key, op.end); err != nil {
				return err
			}
		}
	}
	var traces []TraceEvent
	if len(o.traces) > 0 {
		traces = make([]TraceEvent, len(o.traces))
		copy(traces, o.traces)
	}
	o.Discard()
	for _, ev := range traces {
		emitTrace(o.dst, ev)
	}
	return nil
}

// Discard drops all buffered writes and buffered trace events without writing
// anything to dst.
func (o *Overlay) Discard() {
	o.ops = o.ops[:0]
	clear(o.point)
	o.ranges = o.ranges[:0]
	o.traces = o.traces[:0]
}

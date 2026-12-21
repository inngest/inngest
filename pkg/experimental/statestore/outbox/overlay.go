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
	base          PartitionReader
	dst           BatchWriter
	ops           []overlayOp
	point         *btree.Map[string, overlayPoint]
	ranges        []overlayRange
	onFlush       []func()
	stagedQueue   *StagingQueue
	stagedSeq     uint64
	stagedFlushed bool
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

func (o *Overlay) applyOpToIndex(op overlayOp) {
	switch op.kind {
	case overlayOpSet:
		o.ensureTree()
		o.point.Set(string(op.key), overlayPoint{deleted: false, val: op.val})
	case overlayOpDel:
		o.ensureTree()
		o.point.Set(string(op.key), overlayPoint{deleted: true})
	case overlayOpDelRange:
		// Remove any prior point entries covered by [op.key, op.end) using an O(log N + k)
		// range walk so o.point only contains mutations issued after this DeleteRange.
		if o.point != nil && o.point.Len() > 0 {
			var covered []string
			o.point.Ascend(string(op.key), func(k string, _ overlayPoint) bool {
				if op.end != nil && k >= string(op.end) {
					return false
				}
				covered = append(covered, k)
				return true
			})
			for _, k := range covered {
				o.point.Delete(k)
			}
		}
		o.ranges = append(o.ranges, overlayRange{start: op.key, end: op.end})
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
	op := overlayOp{kind: overlayOpSet, key: kc, val: vc}
	o.ops = append(o.ops, op)
	o.applyOpToIndex(op)
	return nil
}

// Delete buffers a point deletion in the overlay.
func (o *Overlay) Delete(logicalKey []byte) error {
	kc := make([]byte, len(logicalKey))
	copy(kc, logicalKey)
	op := overlayOp{kind: overlayOpDel, key: kc}
	o.ops = append(o.ops, op)
	o.applyOpToIndex(op)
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
	op := overlayOp{kind: overlayOpDelRange, key: sc, end: ec}
	o.ops = append(o.ops, op)
	o.applyOpToIndex(op)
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

func cloneOverlayOps(ops []overlayOp) []overlayOp {
	if len(ops) == 0 {
		return nil
	}
	out := make([]overlayOp, len(ops))
	copy(out, ops)
	return out
}

func replayOverlayOps(dst BatchWriter, ops []overlayOp) error {
	raw := unwrapBatchWriter(dst)
	if raw == nil {
		return fmt.Errorf("%w: nil destination batch writer", ErrInvalidIntent)
	}
	if ew, ok := raw.(errBatchWriter); ok {
		return ew.err
	}
	if mw, ok := raw.(*multiBatchWriter); ok {
		for _, child := range mw.writers {
			if err := replayOverlayOps(child, ops); err != nil {
				return err
			}
		}
		return nil
	}
	if sw, ok := raw.(*stagingQueueWriter); ok {
		return sw.q.appendOps(sw.seq, ops)
	}
	for _, op := range ops {
		switch op.kind {
		case overlayOpSet:
			if err := raw.Set(op.key, op.val); err != nil {
				return err
			}
		case overlayOpDel:
			if err := raw.Delete(op.key); err != nil {
				return err
			}
		case overlayOpDelRange:
			if err := raw.DeleteRange(op.key, op.end); err != nil {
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
	if o.stagedQueue != nil {
		if o.stagedFlushed {
			return fmt.Errorf("%w: record overlay for seq %d already flushed", ErrInvalidIntent, o.stagedSeq)
		}
		if err := o.stagedQueue.validateAppendSeq(o.stagedSeq); err != nil {
			return err
		}
	}
	if err := replayOverlayOps(o.dst, o.ops); err != nil {
		return err
	}
	if o.stagedQueue != nil {
		o.stagedFlushed = true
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
	clear(o.ops)
	o.ops = o.ops[:0]
	if o.point != nil {
		o.point.Clear()
	}
	clear(o.ranges)
	o.ranges = o.ranges[:0]
	clear(o.onFlush)
	o.onFlush = o.onFlush[:0]
}

type stagedRecord struct {
	seq uint64
	ops []overlayOp
}

// StagingQueue manages a bounded FIFO of staged-but-unapplied WAL records
// layered over a committed PartitionReader for DeferEngineApply runtimes.
//
// StagingQueue implements PartitionReader using an aggregated B-tree view over
// base so Get, ScanPrefix, ScanRange, and ScanKeys run in O(log N + k) time.
// Callers stage each record atomically via BeginRecord, append committed
// staged records via Flush or AppendStaged, drop applied records via
// PopAppliedThrough once Pebble applies them so staging memory stays bounded,
// and discard failed records via TruncateFrom or DiscardAll on any WAL append
// or commit failure.
//
// Any WAL commit failure must call TruncateFrom(failedSeq) (or DiscardAll) so
// uncommitted mutations such as cached destination outcomes are never visible
// to subsequent retries. Runtimes that already maintain their own per-record
// staging queue (such as KVGroup) should expose a PartitionReader directly
// from that queue instead of double-buffering.
//
// StagingQueue is not safe for concurrent use by multiple goroutines.
type StagingQueue struct {
	base    PartitionReader
	view    *Overlay
	records []stagedRecord
}

// NewStagingQueue creates a StagingQueue reading through committed base.
func NewStagingQueue(base PartitionReader) *StagingQueue {
	return &StagingQueue{
		base: base,
		view: NewOverlay(base, nil),
	}
}

func (q *StagingQueue) ensureView() *Overlay {
	if q.view == nil {
		q.view = NewOverlay(q.base, nil)
	}
	return q.view
}

func (q *StagingQueue) validateAppendSeq(seq uint64) error {
	if q == nil {
		return fmt.Errorf("%w: nil staging queue", ErrInvalidIntent)
	}
	if seq == 0 {
		return fmt.Errorf("%w: zero staging seq", ErrInvalidIntent)
	}
	if n := len(q.records); n > 0 && seq <= q.records[n-1].seq {
		return fmt.Errorf("%w: non-monotonic staging seq %d <= %d", ErrInvalidIntent, seq, q.records[n-1].seq)
	}
	return nil
}

func (q *StagingQueue) appendOps(seq uint64, ops []overlayOp) error {
	if err := q.validateAppendSeq(seq); err != nil {
		return err
	}
	opsCopy := cloneOverlayOps(ops)
	q.records = append(q.records, stagedRecord{seq: seq, ops: opsCopy})
	v := q.ensureView()
	for _, op := range opsCopy {
		v.applyOpToIndex(op)
	}
	return nil
}

func (q *StagingQueue) rebuildView() {
	v := q.ensureView()
	v.Discard()
	for _, rec := range q.records {
		for _, op := range rec.ops {
			v.applyOpToIndex(op)
		}
	}
}

// BeginRecord creates a per-record atomic Overlay reading through committed
// base plus all prior unapplied staged records in q. Calling Flush on the
// returned Overlay (or passing it to AppendStaged) replays the record's writes
// into walWriter (if non-nil) and then appends the record at seq to q. If
// walWriter returns an error, q is left untouched.
func (q *StagingQueue) BeginRecord(seq uint64, walWriter BatchWriter) *Overlay {
	if q == nil {
		return NewOverlay(nil, errBatchWriter{err: fmt.Errorf("%w: nil staging queue", ErrInvalidIntent)})
	}
	sw := &stagingQueueWriter{q: q, seq: seq}
	var dst BatchWriter = sw
	if walWriter != nil {
		dst = MultiBatchWriter(walWriter, sw)
	}
	ov := NewOverlay(q, dst)
	ov.stagedQueue = q
	ov.stagedSeq = seq
	return ov
}

// AppendStaged flushes recOv (if not already flushed by BeginRecord) and
// appends its staged writes at seq to q. If recOv was created by
// BeginRecord(seq, walWriter) and already flushed cleanly, AppendStaged is an
// idempotent no-op.
func (q *StagingQueue) AppendStaged(seq uint64, recOv *Overlay) error {
	if q == nil {
		return fmt.Errorf("%w: nil staging queue", ErrInvalidIntent)
	}
	if recOv == nil {
		return fmt.Errorf("%w: nil record overlay", ErrInvalidIntent)
	}
	if seq == 0 {
		return fmt.Errorf("%w: zero staging seq", ErrInvalidIntent)
	}
	if recOv.stagedQueue != nil {
		if recOv.stagedQueue != q || recOv.stagedSeq != seq {
			return fmt.Errorf("%w: overlay bound to different staging queue or seq", ErrInvalidIntent)
		}
		if recOv.stagedFlushed {
			if len(recOv.ops) > 0 {
				return fmt.Errorf("%w: record overlay for seq %d modified after flush", ErrInvalidIntent, seq)
			}
			return nil
		}
		return recOv.Flush()
	}
	if err := q.validateAppendSeq(seq); err != nil {
		return err
	}
	opsCopy := cloneOverlayOps(recOv.ops)
	if recOv.dst != nil {
		if err := replayOverlayOps(recOv.dst, opsCopy); err != nil {
			return err
		}
	}
	if err := q.appendOps(seq, opsCopy); err != nil {
		return err
	}
	var callbacks []func()
	if len(recOv.onFlush) > 0 {
		callbacks = make([]func(), len(recOv.onFlush))
		copy(callbacks, recOv.onFlush)
	}
	recOv.Discard()
	for _, fn := range callbacks {
		fn()
	}
	return nil
}

// PopAppliedThrough drops all staged records with seq <= appliedSeq after
// Pebble has durably applied them, rebuilding the aggregated view from any
// remaining unapplied records so staging memory stays bounded.
func (q *StagingQueue) PopAppliedThrough(appliedSeq uint64) {
	if q == nil || len(q.records) == 0 {
		return
	}
	cut := 0
	for cut < len(q.records) && q.records[cut].seq <= appliedSeq {
		cut++
	}
	if cut == 0 {
		return
	}
	if cut == len(q.records) {
		clear(q.records)
		q.records = nil
		if q.view != nil {
			q.view.Discard()
		}
		return
	}
	rem := make([]stagedRecord, len(q.records)-cut)
	copy(rem, q.records[cut:])
	clear(q.records)
	q.records = rem
	q.rebuildView()
}

// TruncateFrom discards failedSeq and every record staged after it from q and
// rebuilds the aggregated view from the remaining earlier records. Callers
// must invoke TruncateFrom (or DiscardAll) whenever a WAL append or commit
// fails so subsequent retries never see uncommitted writes.
func (q *StagingQueue) TruncateFrom(failedSeq uint64) {
	if q == nil || len(q.records) == 0 {
		return
	}
	cut := len(q.records)
	for i, rec := range q.records {
		if rec.seq >= failedSeq {
			cut = i
			break
		}
	}
	if cut == len(q.records) {
		return
	}
	if cut == 0 {
		clear(q.records)
		q.records = nil
		if q.view != nil {
			q.view.Discard()
		}
		return
	}
	rem := make([]stagedRecord, cut)
	copy(rem, q.records[:cut])
	clear(q.records)
	q.records = rem
	q.rebuildView()
}

// DiscardAll removes every unapplied staged record and clears the aggregated
// staging view (for example on leadership loss, fencing, or snapshot install).
func (q *StagingQueue) DiscardAll() {
	if q == nil {
		return
	}
	clear(q.records)
	q.records = nil
	if q.view != nil {
		q.view.Discard()
	}
}

// Len returns the number of staged-but-unapplied records currently retained.
func (q *StagingQueue) Len() int {
	if q == nil {
		return 0
	}
	return len(q.records)
}

// Snapshot returns an O(1) copy-on-write read-only PartitionReader view of q's
// current staged state layered over q.base, together with the highest staged
// record sequence currently buffered in q (0 if empty). The returned reader is
// isolated from subsequent StagingQueue mutations so callers can release
// StagingQueue locks before performing base-store I/O or running handlers.
func (q *StagingQueue) Snapshot() (PartitionReader, uint64) {
	if q == nil {
		return nil, 0
	}
	v := q.ensureView()
	var lastSeq uint64
	if n := len(q.records); n > 0 {
		lastSeq = q.records[n-1].seq
	}
	var rangesCopy []overlayRange
	if len(v.ranges) > 0 {
		rangesCopy = make([]overlayRange, len(v.ranges))
		copy(rangesCopy, v.ranges)
	}
	snap := &Overlay{
		base:   v.base,
		point:  v.point.Copy(),
		ranges: rangesCopy,
	}
	return snap, lastSeq
}

// Get reads logicalKey through the aggregated staging view on top of base.
func (q *StagingQueue) Get(logicalKey []byte) ([]byte, bool, error) {
	if q == nil {
		return nil, false, nil
	}
	return q.ensureView().Get(logicalKey)
}

// ScanPrefix visits all visible keys starting with prefix in ascending order.
func (q *StagingQueue) ScanPrefix(prefix []byte, fn func(key, val []byte) error) error {
	if q == nil {
		return nil
	}
	return q.ensureView().ScanPrefix(prefix, fn)
}

// ScanRange visits all visible key/value pairs in [start, end) in ascending order.
func (q *StagingQueue) ScanRange(start, end []byte, fn func(key, val []byte) error) error {
	if q == nil {
		return nil
	}
	return q.ensureView().ScanRange(start, end, fn)
}

// ScanKeys visits all visible keys in [start, end) in ascending order.
func (q *StagingQueue) ScanKeys(start, end []byte, fn func(key []byte) error) error {
	if q == nil {
		return nil
	}
	return q.ensureView().ScanKeys(start, end, fn)
}

type stagingQueueWriter struct {
	q   *StagingQueue
	seq uint64
}

func (s *stagingQueueWriter) Set(logicalKey, value []byte) error {
	kc := make([]byte, len(logicalKey))
	copy(kc, logicalKey)
	var vc []byte
	if value != nil {
		vc = make([]byte, len(value))
		copy(vc, value)
	}
	return s.q.appendOps(s.seq, []overlayOp{{kind: overlayOpSet, key: kc, val: vc}})
}

func (s *stagingQueueWriter) Delete(logicalKey []byte) error {
	kc := make([]byte, len(logicalKey))
	copy(kc, logicalKey)
	return s.q.appendOps(s.seq, []overlayOp{{kind: overlayOpDel, key: kc}})
}

func (s *stagingQueueWriter) DeleteRange(startLogical, endLogical []byte) error {
	sc := make([]byte, len(startLogical))
	copy(sc, startLogical)
	var ec []byte
	if endLogical != nil {
		ec = make([]byte, len(endLogical))
		copy(ec, endLogical)
	}
	return s.q.appendOps(s.seq, []overlayOp{{kind: overlayOpDelRange, key: sc, end: ec}})
}

type errBatchWriter struct {
	err error
}

func (e errBatchWriter) Set(_, _ []byte) error         { return e.err }
func (e errBatchWriter) Delete(_ []byte) error         { return e.err }
func (e errBatchWriter) DeleteRange(_, _ []byte) error { return e.err }

type multiBatchWriter struct {
	writers []BatchWriter
}

// MultiBatchWriter fans out every Set, Delete, and DeleteRange to each non-nil
// writer in order. If zero non-nil writers are provided, it returns a
// BatchWriter whose methods return ErrInvalidIntent rather than silently
// dropping writes.
func MultiBatchWriter(writers ...BatchWriter) BatchWriter {
	var filtered []BatchWriter
	for _, w := range writers {
		if w == nil {
			continue
		}
		if mw, ok := w.(*multiBatchWriter); ok {
			filtered = append(filtered, mw.writers...)
			continue
		}
		filtered = append(filtered, w)
	}
	if len(filtered) == 0 {
		return errBatchWriter{err: fmt.Errorf("%w: MultiBatchWriter requires at least one non-nil writer", ErrInvalidIntent)}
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

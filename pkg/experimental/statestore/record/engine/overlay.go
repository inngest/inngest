package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

const (
	// Pooled overlay buffer size classes: 13 power-of-two tiers from 256 B
	// (1<<8) through 1 MiB (1<<20). Payloads > 1 MiB allocate exact-sized
	// unpooled buffers (class == -1) so jumbo 4-32 MiB steps never round up.
	minRunBufShift     = 8
	maxRunPoolBufShift = 20
	numRunBufClasses   = maxRunPoolBufShift - minRunBufShift + 1

	// runOverlayRecCost charges fixed Go struct + metadata overhead per
	// staged overlay record against the overlay memory budget.
	runOverlayRecCost int64 = 384

	// defaultRunOverlayMaxBytes and defaultRunOverlayMaxItems bound total
	// uncommitted + unapplied overlay records before Admit / primary writes
	// shed load with ErrOverlayFull.
	defaultRunOverlayMaxBytes int64 = 64 << 20
	defaultRunOverlayMaxItems       = 131072

	// runOverlayStepIdxThreshold is the per-run chain length above which
	// runOverlayChain lazily builds stepIdx for O(1) same-step lookups.
	runOverlayStepIdxThreshold = 8

	// maxRunOverlayApplyBatch caps how many committed overlay records a
	// single Staging.Apply(upTo) step drains before returning to shard.Runtime.
	maxRunOverlayApplyBatch = 256
)

// ErrOverlayFull is returned when a primary mutation cannot fit within the
// run overlay memory or item budget. Classified as shard.ClassTransient.
var ErrOverlayFull = errors.New("engine: run overlay memory budget exceeded")

// Overlay record classification bitmask stored in runOverlayRec.flags.
const (
	ovFlagStructural      uint8 = 1 << 0 // Create, Delete, Migrate
	ovFlagSaveStep        uint8 = 1 << 1 // AppendItem (SaveStep)
	ovFlagPendingMut      uint8 = 1 << 2 // SetPending, Pending-mutating SaveStep, or InboxOp
	ovFlagDeferOp         uint8 = 1 << 3 // PutSubRecord, SetSubRecordStatus
	ovFlagInboxOp         uint8 = 1 << 4 // Mailbox ops
	ovFlagBypassAdmission uint8 = 1 << 5 // DeleteRecord, DropPayload, DeleteMailboxWait
)

// runOBuf is a pooled byte buffer backing one staged WAL payload in runOverlay.
// class is in [0, numRunBufClasses) for pooled buffers or -1 for exact-sized
// unpooled jumbo buffers (> 1 MiB).
type runOBuf struct {
	b     []byte
	class int
}

var (
	runOverlayRecPool = sync.Pool{
		New: func() any {
			return new(runOverlayRec)
		},
	}
	runOverlayChainPool = sync.Pool{
		New: func() any {
			return new(runOverlayChain)
		},
	}
	runBufPools [numRunBufClasses]sync.Pool
)

// runBufCeilClass returns the smallest pool class whose capacity is >= n
// (for 0 < n <= 1<<maxRunPoolBufShift).
func runBufCeilClass(n int) int {
	if n <= 1<<minRunBufShift {
		return 0
	}
	return bits.Len(uint(n-1)) - minRunBufShift
}

// runBufFloorClass returns the largest pool class whose capacity is <= capBytes
// so an undersized buffer can never poison a larger pool tier on release.
func runBufFloorClass(capBytes int) int {
	if capBytes < 1<<minRunBufShift {
		return -1
	}
	return bits.Len(uint(capBytes)) - 1 - minRunBufShift
}

func runBufSizeAndClass(n int) (size int, class int) {
	if n <= 0 {
		return 0, -1
	}
	if n <= 1<<maxRunPoolBufShift {
		class = runBufCeilClass(n)
		return 1 << (class + minRunBufShift), class
	}
	return n, -1
}

func getRunBuf(n int) *runOBuf {
	size, class := runBufSizeAndClass(n)
	if size == 0 {
		return nil
	}
	if class < 0 {
		return &runOBuf{
			b:     make([]byte, 0, size),
			class: -1,
		}
	}
	if b, ok := runBufPools[class].Get().(*runOBuf); ok && b != nil && cap(b.b) >= size {
		b.b = b.b[:0]
		b.class = class
		return b
	}
	return &runOBuf{
		b:     make([]byte, 0, size),
		class: class,
	}
}

func putRunBuf(b *runOBuf) {
	if b == nil {
		return
	}
	c := cap(b.b)
	if b.class < 0 || c < 1<<minRunBufShift || c > 1<<maxRunPoolBufShift {
		b.b = nil
		return
	}
	fc := runBufFloorClass(c)
	if fc < 0 || fc >= numRunBufClasses {
		b.b = nil
		return
	}
	b.class = fc
	b.b = b.b[:0]
	runBufPools[fc].Put(b)
}

func runOverlayPayloadCost(payloadLen int) int64 {
	size, _ := runBufSizeAndClass(payloadLen)
	return runOverlayRecCost + int64(size)
}

// runOverlayRec is one WAL-staged Run mutation residing in the per-run overlay
// chain (sp.overlay[runID]) and the global FIFO apply queue (applyQ) until
// Apply materializes it into RunIndex + off-heap slabs or Truncate/Reset drops it.
type runOverlayRec struct {
	lsn     uint64
	partSeq partition.PartitionSeq
	cost    int64
	runID   ulid.ULID
	subOp   uint8
	flags   uint8

	decoded  decodedWALRecord
	payload  []byte // 3-index subslice of buf.b (cap == len)
	buf      *runOBuf
	stepID   string // cached for fast-path SaveStep conflict & merge
	stepData []byte // 3-index subslice of buf.b for fast-path SaveStep

	// Per-run doubly-linked list guarded by sp.mu (ascending lsn).
	// inSprig is atomic so lock-free post-apply checks in ApplyOverlayUpTo,
	// ApplyPartitionOp, and applyOverlayRec observe sp.unlinkOverlayLocked
	// without racing against concurrent sp.mu holders.
	runPrev *runOverlayRec
	runNext *runOverlayRec
	inSprig atomic.Bool

	// Global FIFO queue guarded by applyQ.mu (ascending lsn).
	qPrev    *runOverlayRec
	qNext    *runOverlayRec
	inApplyQ bool

	// refs counts active owners:
	//   - primary starts at 2 (overlay + primary caller through rt.Finish)
	//   - follower / replay starts at 1 (overlay only)
	//   - off-lock cold readers temporarily Add(1) under sp.mu.RLock()
	// Reaching 0 returns buf and rec to their pools.
	refs atomic.Int32
}

// runOverlayChain links all staged/unapplied overlay records for a single runID
// in strictly ascending LSN order under its sprig lock sp.mu.
type runOverlayChain struct {
	head            *runOverlayRec
	tail            *runOverlayRec
	count           int
	structCount     int
	pendingMutCount int
	deferOpCount    int
	inboxOpCount    int
	// stepIdx maps stepID -> latest SaveStep rec in the chain when count > 8.
	stepIdx map[string]*runOverlayRec
}

func (c *runOverlayChain) appendLocked(r *runOverlayRec) {
	r.runPrev = c.tail
	r.runNext = nil
	if c.tail != nil {
		c.tail.runNext = r
	} else {
		c.head = r
	}
	c.tail = r
	r.inSprig.Store(true)
	c.count++
	if r.flags&ovFlagStructural != 0 {
		c.structCount++
	}
	if r.flags&ovFlagPendingMut != 0 {
		c.pendingMutCount++
	}
	if r.flags&ovFlagDeferOp != 0 {
		c.deferOpCount++
	}
	if r.flags&ovFlagInboxOp != 0 {
		c.inboxOpCount++
	}
	if c.stepIdx != nil {
		if r.flags&ovFlagSaveStep != 0 {
			c.stepIdx[r.stepID] = r
		}
	} else if c.count > runOverlayStepIdxThreshold {
		c.stepIdx = make(map[string]*runOverlayRec, c.count)
		for cur := c.head; cur != nil; cur = cur.runNext {
			if cur.flags&ovFlagSaveStep != 0 {
				c.stepIdx[cur.stepID] = cur
			}
		}
	}
}

func (c *runOverlayChain) unlinkLocked(r *runOverlayRec) {
	if !r.inSprig.Load() {
		return
	}
	hadPrev := r.runPrev != nil
	if r.runPrev != nil {
		r.runPrev.runNext = r.runNext
	} else {
		c.head = r.runNext
	}
	if r.runNext != nil {
		r.runNext.runPrev = r.runPrev
	} else {
		c.tail = r.runPrev
	}
	r.runPrev = nil
	r.runNext = nil
	r.inSprig.Store(false)
	c.count--
	if r.flags&ovFlagStructural != 0 {
		c.structCount--
	}
	if r.flags&ovFlagPendingMut != 0 {
		c.pendingMutCount--
	}
	if r.flags&ovFlagDeferOp != 0 {
		c.deferOpCount--
	}
	if r.flags&ovFlagInboxOp != 0 {
		c.inboxOpCount--
	}
	if c.stepIdx != nil && r.flags&ovFlagSaveStep != 0 && c.stepIdx[r.stepID] == r {
		delete(c.stepIdx, r.stepID)
		// Only non-head unlinks (e.g., Truncate) can expose an earlier
		// SaveStep for the same stepID in the chain; FIFO head unlinks during
		// Apply have hadPrev == false and stay O(1).
		if hadPrev {
			for cur := c.tail; cur != nil; cur = cur.runPrev {
				if cur.flags&ovFlagSaveStep != 0 && cur.stepID == r.stepID {
					c.stepIdx[r.stepID] = cur
					break
				}
			}
		}
	}
}

// findSaveStepLocked returns the latest SaveStep overlay rec for stepID in c,
// using O(1) stepIdx lookup when count > 8 or a linear L1-cache scan otherwise.
func (c *runOverlayChain) findSaveStepLocked(stepID string) *runOverlayRec {
	if c == nil || c.count == 0 {
		return nil
	}
	if c.stepIdx != nil {
		return c.stepIdx[stepID]
	}
	for cur := c.tail; cur != nil; cur = cur.runPrev {
		if cur.flags&ovFlagSaveStep != 0 && cur.stepID == stepID {
			return cur
		}
	}
	return nil
}

func (sp *indexSprig) linkOverlayLocked(r *runOverlayRec) {
	if sp.overlay == nil {
		sp.overlay = make(map[ulid.ULID]*runOverlayChain)
	}
	chain := sp.overlay[r.runID]
	if chain == nil {
		chain = runOverlayChainPool.Get().(*runOverlayChain)
		*chain = runOverlayChain{}
		sp.overlay[r.runID] = chain
	}
	chain.appendLocked(r)
}

func (sp *indexSprig) unlinkOverlayLocked(r *runOverlayRec) {
	if r == nil || !r.inSprig.Load() || sp.overlay == nil {
		return
	}
	chain := sp.overlay[r.runID]
	if chain == nil {
		r.inSprig.Store(false)
		r.runPrev = nil
		r.runNext = nil
		return
	}
	chain.unlinkLocked(r)
	if chain.count == 0 {
		delete(sp.overlay, r.runID)
		if len(sp.overlay) == 0 {
			sp.overlay = nil
		}
		clear(chain.stepIdx)
		*chain = runOverlayChain{}
		runOverlayChainPool.Put(chain)
	}
}

func (sp *indexSprig) hasOverlayLocked(runID ulid.ULID) bool {
	return sp.overlay != nil && sp.overlay[runID] != nil
}

func (sp *indexSprig) overlayMinLSNLocked(runID ulid.ULID) uint64 {
	if sp.overlay == nil {
		return 0
	}
	chain := sp.overlay[runID]
	if chain == nil || chain.head == nil {
		return 0
	}
	return chain.head.lsn
}

// runApplyQueue is the FIFO staging/apply queue for Run overlay records.
// Guarded by mu at lockrank.PartGroupApplyQ (rank 26), strictly below
// RunLifecycle [19] -> RunSprig [20] -> PartGroupStageOrder [21] -> RuntimeStage [22].
type runApplyQueue struct {
	mu lockrank.Mutex[lockrank.PartGroupApplyQ]

	head *runOverlayRec
	tail *runOverlayRec

	// Watermarks guarded by mu on writes; committedLSN, persistedLSN, appliedLSN,
	// qBytes, liveBytes, qCount, itemCount, and maxBytes are also readable atomically.
	committedLSN atomic.Uint64
	persistedLSN atomic.Uint64
	appliedLSN   atomic.Uint64
	lastLSN      atomic.Uint64
	gen          uint64

	qBytes    atomic.Int64 // bytes of records currently queued in applyQ
	liveBytes atomic.Int64 // total bytes of all overlay recs with refs > 0
	qCount    atomic.Int64 // records currently queued in applyQ
	itemCount atomic.Int64 // total overlay recs with refs > 0

	maxBytes atomic.Int64
	maxItems int
}

func newRunApplyQueue(maxBytes int64, maxItems int) *runApplyQueue {
	if maxBytes < 0 {
		maxBytes = 0
	}
	if maxItems <= 0 {
		maxItems = defaultRunOverlayMaxItems
	}
	q := &runApplyQueue{
		maxItems: maxItems,
	}
	q.maxBytes.Store(maxBytes)
	return q
}

func (q *runApplyQueue) enqueueLocked(r *runOverlayRec) {
	r.qPrev = q.tail
	r.qNext = nil
	if q.tail != nil {
		q.tail.qNext = r
	} else {
		q.head = r
	}
	q.tail = r
	r.inApplyQ = true
	q.qBytes.Add(r.cost)
	q.qCount.Add(1)
	if r.lsn > q.lastLSN.Load() {
		q.lastLSN.Store(r.lsn)
	}
}

func (q *runApplyQueue) dequeueLocked(r *runOverlayRec) {
	if !r.inApplyQ {
		return
	}
	if r.qPrev != nil {
		r.qPrev.qNext = r.qNext
	} else {
		q.head = r.qNext
	}
	if r.qNext != nil {
		r.qNext.qPrev = r.qPrev
	} else {
		q.tail = r.qPrev
	}
	r.qPrev = nil
	r.qNext = nil
	r.inApplyQ = false
	if q.qBytes.Add(-r.cost) < 0 {
		q.qBytes.Store(0)
	}
	if q.qCount.Add(-1) < 0 {
		q.qCount.Store(0)
	}
}

func (e *Engine) allocOverlayRec(payload []byte, copyBuf bool, initialRefs int32) (*runOverlayRec, error) {
	var (
		buf     *runOBuf
		pView   []byte
		cost    int64
	)
	if copyBuf {
		buf = getRunBuf(len(payload))
		if buf != nil {
			buf.b = append(buf.b[:0], payload...)
			pView = buf.b[:len(payload):len(payload)]
		}
		cost = runOverlayPayloadCost(len(payload))
	} else {
		pView = payload[:len(payload):len(payload)]
		cost = runOverlayPayloadCost(len(payload))
	}
	r := runOverlayRecPool.Get().(*runOverlayRec)
	*r = runOverlayRec{
		cost:    cost,
		payload: pView,
		buf:     buf,
	}
	r.refs.Store(initialRefs)
	e.applyQ.liveBytes.Add(cost)
	e.applyQ.itemCount.Add(1)
	return r, nil
}

func (e *Engine) allocOverlayRecWithBuf(buf *runOBuf, payload []byte, initialRefs int32) *runOverlayRec {
	n := len(payload)
	pView := payload[:n:n]
	cost := runOverlayPayloadCost(n)
	r := runOverlayRecPool.Get().(*runOverlayRec)
	*r = runOverlayRec{
		cost:    cost,
		payload: pView,
		buf:     buf,
	}
	r.refs.Store(initialRefs)
	e.applyQ.liveBytes.Add(cost)
	e.applyQ.itemCount.Add(1)
	return r
}

func (e *Engine) releaseOverlayRec(r *runOverlayRec) {
	if r == nil {
		return
	}
	if r.refs.Add(-1) != 0 {
		return
	}
	cost := r.cost
	buf := r.buf
	*r = runOverlayRec{}
	runOverlayRecPool.Put(r)
	putRunBuf(buf)
	if e != nil && e.applyQ != nil {
		if e.applyQ.liveBytes.Add(-cost) < 0 {
			e.applyQ.liveBytes.Store(0)
		}
		if e.applyQ.itemCount.Add(-1) < 0 {
			e.applyQ.itemCount.Store(0)
		}
	}
}

func (e *Engine) checkOverlayBudget(cost int64, bypassAdmission bool) error {
	if bypassAdmission || e.applyQ == nil {
		return nil
	}
	maxBytes := e.applyQ.maxBytes.Load()
	if maxBytes > 0 {
		cur := e.applyQ.qBytes.Load()
		if cost > maxBytes || cur > maxBytes-cost {
			return ErrOverlayFull
		}
	}
	if e.applyQ.maxItems > 0 && e.applyQ.qCount.Load()+1 > int64(e.applyQ.maxItems) {
		return ErrOverlayFull
	}
	return nil
}

func overlayFlagsForSubOp(subOp uint8, d *decodedWALRecord) uint8 {
	switch subOp {
	case runWALOpCreate, runWALOpMigrateRun:
		return ovFlagStructural
	case runWALOpDeleteRun:
		return ovFlagStructural | ovFlagBypassAdmission
	case runWALOpSaveStep:
		return ovFlagSaveStep
	case runWALOpSavePending:
		return ovFlagPendingMut
	case runWALOpDeferOp:
		f := ovFlagDeferOp
		if d != nil {
			if dec, ok := d.payload.(*decodedWALSubRecordOp); ok && dec.SubOp == subRecSubSetStatus && dec.DropPayload {
				f |= ovFlagBypassAdmission
			}
		}
		return f
	case runWALOpInboxOp:
		f := ovFlagInboxOp | ovFlagPendingMut
		if d != nil {
			if dec, ok := d.payload.(*decodedWALMailboxOp); ok && dec.SubOp == mailboxSubDeleteWait {
				f |= ovFlagBypassAdmission
			}
		}
		return f
	default:
		return 0
	}
}

// --- Zero-Alloc Structural WAL Payload Validator (Admit fast path) ---

func skipStr16(src []byte, off int) (int, error) {
	if len(src)-off < 2 {
		return off, ErrCorruptFrame
	}
	n := int(binary.LittleEndian.Uint16(src[off : off+2]))
	off += 2
	if n > len(src)-off {
		return off, ErrCorruptFrame
	}
	return off + n, nil
}

func skipBytes32(src []byte, off int) ([]byte, int, error) {
	if len(src)-off < 4 {
		return nil, off, ErrCorruptFrame
	}
	n := uint64(binary.LittleEndian.Uint32(src[off : off+4]))
	off += 4
	if n > uint64(len(src)-off) {
		return nil, off, ErrCorruptFrame
	}
	end := off + int(n)
	return src[off:end:end], end, nil
}

func validateMetaAuxFast(buf []byte) error {
	if len(buf) == 0 {
		return nil
	}
	if len(buf) < metaAuxHeaderSize || buf[0] != metaAuxVersion {
		return ErrCorruptFrame
	}
	le := binary.LittleEndian
	flags := buf[1]
	keySectionLen := uint64(le.Uint32(buf[2:6]))
	if keySectionLen > uint64(len(buf)-metaAuxHeaderSize) {
		return ErrCorruptFrame
	}
	end := metaAuxHeaderSize + int(keySectionLen)
	off := metaAuxHeaderSize

	if flags&metaAuxBitIdemExpiresAt != 0 {
		if end-off < 8 {
			return ErrCorruptFrame
		}
		off += 8
	}
	if flags&metaAuxBitLocalKeys != 0 {
		if end-off < 2 {
			return ErrCorruptFrame
		}
		cnt := uint64(le.Uint16(buf[off : off+2]))
		off += 2
		if cnt*16 > uint64(end-off) {
			return ErrCorruptFrame
		}
		off += int(cnt * 16)
	}
	if flags&metaAuxBitGlobalKey != 0 {
		var err error
		if off, err = skipStr16(buf[:end], off); err != nil {
			return err
		}
		if off, err = skipStr16(buf[:end], off); err != nil {
			return err
		}
	}
	if flags&metaAuxBitPrevKeys != 0 {
		if end-off < 2 {
			return ErrCorruptFrame
		}
		cnt := uint64(le.Uint16(buf[off : off+2]))
		off += 2
		if cnt*17 > uint64(end-off) {
			return ErrCorruptFrame
		}
		for i := uint64(0); i < cnt; i++ {
			if end-off < 17 {
				return ErrCorruptFrame
			}
			hasGlobal := buf[off+16]
			off += 17
			if hasGlobal != 0 {
				var err error
				if off, err = skipStr16(buf[:end], off); err != nil {
					return err
				}
				if off, err = skipStr16(buf[:end], off); err != nil {
					return err
				}
			}
		}
	}
	if off != end {
		return ErrCorruptFrame
	}
	if flags&metaAuxBitBody != 0 {
		if _, _, err := skipBytes32(buf, end); err != nil {
			return err
		}
	}
	return nil
}

func validateEventsFast(buf []byte) error {
	if len(buf) == 0 {
		return nil
	}
	if len(buf) < 4 {
		return ErrCorruptFrame
	}
	n := uint64(binary.LittleEndian.Uint32(buf[0:4]))
	off := 4
	if n*4 > uint64(len(buf)-off) {
		return ErrCorruptFrame
	}
	for i := uint64(0); i < n; i++ {
		var err error
		if _, off, err = skipBytes32(buf, off); err != nil {
			return err
		}
	}
	return nil
}

func validateStepInputsFast(buf []byte) error {
	if len(buf) == 0 {
		return nil
	}
	if len(buf) < 4 {
		return ErrCorruptFrame
	}
	n := uint64(binary.LittleEndian.Uint32(buf[0:4]))
	off := 4
	if n*6 > uint64(len(buf)-off) {
		return ErrCorruptFrame
	}
	for i := uint64(0); i < n; i++ {
		var err error
		if off, err = skipStr16(buf, off); err != nil {
			return err
		}
		if _, off, err = skipBytes32(buf, off); err != nil {
			return err
		}
	}
	return nil
}

func validateMailboxStateFast(buf []byte, requireExactlyOneWait bool) error {
	if len(buf) == 0 {
		if requireExactlyOneWait {
			return ErrCorruptFrame
		}
		return nil
	}
	le := binary.LittleEndian
	off := 0
	if len(buf)-off < 4 {
		return ErrCorruptFrame
	}
	nWaits := uint64(le.Uint32(buf[off : off+4]))
	off += 4
	if requireExactlyOneWait && nWaits != 1 {
		return ErrCorruptFrame
	}
	if nWaits*11 > uint64(len(buf)-off) {
		return ErrCorruptFrame
	}
	var err error
	for i := uint64(0); i < nWaits; i++ {
		if off, err = skipStr16(buf, off); err != nil {
			return err
		}
		if off, err = skipStr16(buf, off); err != nil {
			return err
		}
		if off, err = skipStr16(buf, off); err != nil {
			return err
		}
		if len(buf)-off < 1 {
			return ErrCorruptFrame
		}
		flags := buf[off]
		off++
		if flags&(1<<1) != 0 && flags&(1<<4) != 0 {
			if len(buf)-off < 8 {
				return ErrCorruptFrame
			}
			off += 8
		}
		if _, off, err = skipBytes32(buf, off); err != nil {
			return err
		}
	}
	if len(buf)-off < 4 {
		return ErrCorruptFrame
	}
	nClosed := uint64(le.Uint32(buf[off : off+4]))
	off += 4
	if nClosed*4 > uint64(len(buf)-off) {
		return ErrCorruptFrame
	}
	for i := uint64(0); i < nClosed; i++ {
		if off, err = skipStr16(buf, off); err != nil {
			return err
		}
		if off, err = skipStr16(buf, off); err != nil {
			return err
		}
	}
	if len(buf)-off < 4 {
		return ErrCorruptFrame
	}
	nAns := uint64(le.Uint32(buf[off : off+4]))
	off += 4
	if nAns*6 > uint64(len(buf)-off) {
		return ErrCorruptFrame
	}
	for i := uint64(0); i < nAns; i++ {
		if off, err = skipStr16(buf, off); err != nil {
			return err
		}
		if off, err = skipStr16(buf, off); err != nil {
			return err
		}
		if off, err = skipStr16(buf, off); err != nil {
			return err
		}
	}
	if len(buf)-off >= 4 {
		nTags := uint64(le.Uint32(buf[off : off+4]))
		off += 4
		if nTags*4 > uint64(len(buf)-off) {
			return ErrCorruptFrame
		}
		for i := uint64(0); i < nTags; i++ {
			if off, err = skipStr16(buf, off); err != nil {
				return err
			}
			if off, err = skipStr16(buf, off); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateRunWALPayloadFast structurally validates a wal.RecRunOp payload
// without allocating any Go heap objects (used by runOverlayStaging.Admit).
func validateRunWALPayloadFast(src []byte) error {
	if len(src) < 1 {
		return fmt.Errorf("%w: empty run WAL payload", wal.ErrInvalidRecord)
	}
	subOp := src[0]
	if len(src) < 2 || src[1] != walPayloadVersion {
		switch subOp {
		case runWALOpCreate, runWALOpSaveStep, runWALOpUpdateMeta, runWALOpSavePending,
			runWALOpDeleteRun, runWALOpDeferOp, runWALOpInboxOp, runWALOpMigrateRun,
			runWALOpIncrementMetaSize:
			return ErrCorruptFrame
		default:
			return fmt.Errorf("%w: unknown run WAL sub-opcode %d", wal.ErrInvalidRecord, subOp)
		}
	}
	le := binary.LittleEndian
	var err error

	switch subOp {
	case runWALOpCreate:
		// 2 + 8(now) + 16(id) + 2(flags) + 1(userFlags) + 8(aux) + 8(md) + 8(started) + 4(evtSz) = 57
		if len(src) < 57 {
			return ErrCorruptFrame
		}
		flags := le.Uint16(src[26:28])
		off := 57
		var metaAux, encEvents, encInputs []byte
		if metaAux, off, err = skipBytes32(src, off); err != nil {
			return err
		}
		if encEvents, off, err = skipBytes32(src, off); err != nil {
			return err
		}
		if encInputs, off, err = skipBytes32(src, off); err != nil {
			return err
		}
		if err = validateMetaAuxFast(metaAux); err != nil {
			return err
		}
		if err = validateEventsFast(encEvents); err != nil {
			return err
		}
		if err = validateStepInputsFast(encInputs); err != nil {
			return err
		}
		if len(src)-off < 4 {
			return ErrCorruptFrame
		}
		nItems := uint64(le.Uint32(src[off : off+4]))
		off += 4
		if nItems*8 > uint64(len(src)-off) {
			return ErrCorruptFrame
		}
		for i := uint64(0); i < nItems; i++ {
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
			if _, off, err = skipBytes32(src, off); err != nil {
				return err
			}
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
		}
		if len(src)-off >= 4 {
			off += 4
		}
		if flags&hdrFlagHasQueueRoute != 0 && len(src)-off < 16 {
			return ErrCorruptFrame
		}
		return nil

	case runWALOpSaveStep:
		if len(src) < 26 {
			return ErrCorruptFrame
		}
		off := 26
		if off, err = skipStr16(src, off); err != nil {
			return err
		}
		if _, off, err = skipBytes32(src, off); err != nil {
			return err
		}
		if len(src)-off < 8 {
			return ErrCorruptFrame
		}
		off += 8
		if len(src)-off >= 2 {
			if _, err = skipStr16(src, off); err != nil {
				return err
			}
		}
		return nil

	case runWALOpSavePending:
		if len(src) < 30 {
			return ErrCorruptFrame
		}
		n := uint64(le.Uint32(src[26:30]))
		off := 30
		if n*2 > uint64(len(src)-off) {
			return ErrCorruptFrame
		}
		for i := uint64(0); i < n; i++ {
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
		}
		return nil

	case runWALOpUpdateMeta:
		if len(src) < 29 {
			return ErrCorruptFrame
		}
		flags := src[26]
		off := 29
		if flags&walMetaPatchAuxVersion != 0 {
			if len(src)-off < 8 {
				return ErrCorruptFrame
			}
			off += 8
		}
		if flags&walMetaPatchStartedAtMS != 0 {
			if len(src)-off < 8 {
				return ErrCorruptFrame
			}
			off += 8
		}
		if flags&walMetaPatchReplaceBody != 0 {
			if _, _, err = skipBytes32(src, off); err != nil {
				return err
			}
		}
		return nil

	case runWALOpIncrementMetaSize:
		if len(src) < 34 {
			return ErrCorruptFrame
		}
		return nil

	case runWALOpDeleteRun:
		// 2 + 8 + 16 + 1 + 4 + 2 = 33
		if len(src) < 33 {
			return ErrCorruptFrame
		}
		nTombs := int(le.Uint16(src[31:33]))
		off := 33
		if nTombs*walDeleteTombSize > len(src)-off {
			return ErrCorruptFrame
		}
		off += nTombs * walDeleteTombSize
		if len(src)-off >= 2 {
			if nextOff, nsErr := skipStr16(src, off); nsErr == nil {
				off = nextOff
				if nextOff2, kErr := skipStr16(src, off); kErr == nil {
					off = nextOff2
					if len(src)-off >= 8 {
						off += 8
						if len(src)-off >= 2 {
							nPrev := int(le.Uint16(src[off : off+2]))
							off += 2
							if nPrev > 0 && nPrev*4 > len(src)-off {
								return ErrCorruptFrame
							}
						}
					}
				}
			}
		}
		return nil

	case runWALOpDeferOp:
		if len(src) < 27 {
			return ErrCorruptFrame
		}
		sub := src[2]
		off := 27
		switch sub {
		case subRecSubPut:
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
			if len(src)-off < 2 {
				return ErrCorruptFrame
			}
			hasMeta := src[off+1] != 0
			off += 2
			if hasMeta {
				if _, off, err = skipBytes32(src, off); err != nil {
					return err
				}
			}
			if _, off, err = skipBytes32(src, off); err != nil {
				return err
			}
			if len(src)-off < 18 { // maxCount(8) + maxAgg(8) + overflowStatus(1) + reject(1)
				return ErrCorruptFrame
			}
			return nil
		case subRecSubSetStatus:
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
			if len(src)-off < 2 {
				return ErrCorruptFrame
			}
			return nil
		default:
			return ErrCorruptFrame
		}

	case runWALOpInboxOp:
		if len(src) < 27 {
			return ErrCorruptFrame
		}
		sub := src[2]
		off := 27
		switch sub {
		case mailboxSubSaveItem:
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
			if _, off, err = skipBytes32(src, off); err != nil {
				return err
			}
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
			if len(src)-off < 16 {
				return ErrCorruptFrame
			}
			return nil
		case mailboxSubRecordWait:
			enc, _, err := skipBytes32(src, off)
			if err != nil {
				return err
			}
			return validateMailboxStateFast(enc, true)
		case mailboxSubTimeoutWait:
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
			if _, _, err = skipBytes32(src, off); err != nil {
				return err
			}
			return nil
		case mailboxSubClose, mailboxSubDeleteWait:
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
			if _, err = skipStr16(src, off); err != nil {
				return err
			}
			return nil
		default:
			return ErrCorruptFrame
		}

	case runWALOpMigrateRun:
		// 2 + 8 + 16 + 2 + 1 + 8*6 + 4 = 81
		if len(src) < 81 {
			return ErrCorruptFrame
		}
		flags := le.Uint16(src[26:28])
		off := 81
		var metaAux, encEvents, encInputs []byte
		if metaAux, off, err = skipBytes32(src, off); err != nil {
			return err
		}
		if encEvents, off, err = skipBytes32(src, off); err != nil {
			return err
		}
		if encInputs, off, err = skipBytes32(src, off); err != nil {
			return err
		}
		if err = validateMetaAuxFast(metaAux); err != nil {
			return err
		}
		if err = validateEventsFast(encEvents); err != nil {
			return err
		}
		if err = validateStepInputsFast(encInputs); err != nil {
			return err
		}
		// Items
		if len(src)-off < 4 {
			return ErrCorruptFrame
		}
		nItems := uint64(le.Uint32(src[off : off+4]))
		off += 4
		if nItems*8 > uint64(len(src)-off) {
			return ErrCorruptFrame
		}
		for i := uint64(0); i < nItems; i++ {
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
			if _, off, err = skipBytes32(src, off); err != nil {
				return err
			}
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
		}
		// Order
		if len(src)-off < 4 {
			return ErrCorruptFrame
		}
		nOrder := uint64(le.Uint32(src[off : off+4]))
		off += 4
		if nOrder*2 > uint64(len(src)-off) {
			return ErrCorruptFrame
		}
		for i := uint64(0); i < nOrder; i++ {
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
		}
		// Pending
		if len(src)-off < 4 {
			return ErrCorruptFrame
		}
		nPend := uint64(le.Uint32(src[off : off+4]))
		off += 4
		if nPend*2 > uint64(len(src)-off) {
			return ErrCorruptFrame
		}
		for i := uint64(0); i < nPend; i++ {
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
		}
		// SubRecords
		if len(src)-off < 4 {
			return ErrCorruptFrame
		}
		nSubs := uint64(le.Uint32(src[off : off+4]))
		off += 4
		if nSubs*10 > uint64(len(src)-off) {
			return ErrCorruptFrame
		}
		for i := uint64(0); i < nSubs; i++ {
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
			if off, err = skipStr16(src, off); err != nil {
				return err
			}
			if len(src)-off < 2 {
				return ErrCorruptFrame
			}
			hasMeta := src[off+1] != 0
			off += 2
			if hasMeta {
				if _, off, err = skipBytes32(src, off); err != nil {
					return err
				}
			}
			if _, off, err = skipBytes32(src, off); err != nil {
				return err
			}
		}
		// Mailbox
		var encMailbox []byte
		if encMailbox, off, err = skipBytes32(src, off); err != nil {
			return err
		}
		if len(encMailbox) > 0 {
			if err = validateMailboxStateFast(encMailbox, false); err != nil {
				return err
			}
		}
		if len(src)-off >= 4 {
			off += 4
		}
		if flags&hdrFlagHasQueueRoute != 0 && len(src)-off < 16 {
			return ErrCorruptFrame
		}
		return nil

	default:
		return fmt.Errorf("%w: unknown run WAL sub-opcode %d", wal.ErrInvalidRecord, subOp)
	}
}

// --- runOverlayStaging (shard.Staging + StagingResetter + StagingPersistedCommitNoDrainer) ---

type runOverlayStaging struct {
	eng *Engine
	q   *runApplyQueue
}

var (
	_ shard.Staging                         = (*runOverlayStaging)(nil)
	_ shard.StagingResetter                 = (*runOverlayStaging)(nil)
	_ shard.StagingPersistedCommitNoDrainer = (*runOverlayStaging)(nil)
)

func newRunOverlayStaging(eng *Engine) *runOverlayStaging {
	return &runOverlayStaging{
		eng: eng,
		q:   eng.applyQ,
	}
}

func (s *runOverlayStaging) SetMaxBytes(maxBytes int64) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	s.q.maxBytes.Store(maxBytes)
}

func (s *runOverlayStaging) MaxBytes() int64 {
	return s.q.maxBytes.Load()
}

func (s *runOverlayStaging) PendingBytes() int64 {
	return s.q.qBytes.Load()
}

func (s *runOverlayStaging) PendingCount() int64 {
	return s.q.qCount.Load()
}

func (s *runOverlayStaging) LastLSN() uint64 {
	return s.q.lastLSN.Load()
}

func (s *runOverlayStaging) Bytes() int64 {
	return s.q.qBytes.Load()
}

func (s *runOverlayStaging) SetLastLSN(lsn uint64) {
	s.q.mu.Lock()
	if lsn > s.q.lastLSN.Load() {
		s.q.lastLSN.Store(lsn)
	}
	s.q.mu.Unlock()
}

func (s *runOverlayStaging) SetPersistedCommitLSN(lsn uint64) {
	s.SetPersistedCommitLSNNoDrain(lsn)
}

func (s *runOverlayStaging) SetPersistedCommitLSNNoDrain(lsn uint64) {
	for {
		cur := s.q.persistedLSN.Load()
		if lsn <= cur || s.q.persistedLSN.CompareAndSwap(cur, lsn) {
			return
		}
	}
}

func (s *runOverlayStaging) MinNonTruncatableLSN() uint64 {
	return max(s.q.appliedLSN.Load(), s.q.persistedLSN.Load())
}

// AdvanceCommit runs under RuntimeStage [22]: updates atomic committedLSN ONLY.
// NEVER acquires RunSprig [20] or PartGroupStageOrder [21].
func (s *runOverlayStaging) AdvanceCommit(lsn uint64) {
	advanceAtomicMax(&s.q.committedLSN, lsn)
}

func (s *runOverlayStaging) Admit(items []shard.AdmitItem) (bool, error) {
	if len(items) == 0 {
		return true, nil
	}

	// Zero-alloc structural validation completely off-lock.
	hasResetOrTrunc := false
	for i := range items {
		it := &items[i]
		switch it.Kind {
		case shard.AdmitShardReset, shard.AdmitShardTruncate:
			hasResetOrTrunc = true
		case shard.AdmitTermBarrier:
			if len(it.Payload) > 0 {
				if _, err := wal.DecodeTermBarrier(it.Payload); err != nil {
					return false, err
				}
			}
		case shard.AdmitEngineRecord:
			if err := validateRunWALPayloadFast(it.Payload); err != nil {
				return false, err
			}
		}
	}

	maxBytes := s.q.maxBytes.Load()
	maxItems := s.q.maxItems
	if maxBytes <= 0 && maxItems <= 0 {
		return true, nil
	}

	if !hasResetOrTrunc {
		applied := s.q.appliedLSN.Load()
		var addBytes int64
		var addItems int64
		for i := range items {
			it := &items[i]
			if it.Kind != shard.AdmitEngineRecord {
				continue
			}
			if it.LSN > 0 && it.LSN <= applied {
				continue
			}
			c := runOverlayPayloadCost(len(it.Payload))
			if maxBytes > 0 && (c > maxBytes || addBytes > maxBytes-c) {
				return false, nil
			}
			addBytes += c
			addItems++
		}
		if maxBytes > 0 {
			cur := s.q.qBytes.Load()
			if addBytes > maxBytes || cur > maxBytes-addBytes {
				return false, nil
			}
		}
		if maxItems > 0 && s.q.qCount.Load()+addItems > int64(maxItems) {
			return false, nil
		}
		return true, nil
	}

	type simEntry struct {
		lsn  uint64
		cost int64
	}
	s.q.mu.Lock()
	maxBytes = s.q.maxBytes.Load()
	if maxBytes <= 0 && maxItems <= 0 {
		s.q.mu.Unlock()
		return true, nil
	}
	simEntries := make([]simEntry, 0, int(s.q.qCount.Load())+len(items))
	var simBytes int64
	for cur := s.q.head; cur != nil; cur = cur.qNext {
		simEntries = append(simEntries, simEntry{lsn: cur.lsn, cost: cur.cost})
		simBytes += cur.cost
	}
	appliedLSN := s.q.appliedLSN.Load()
	truncFloor := max(appliedLSN, s.q.persistedLSN.Load(), s.q.committedLSN.Load())
	s.q.mu.Unlock()

	for i := range items {
		it := &items[i]
		switch it.Kind {
		case shard.AdmitShardReset:
			if it.AnchorLSN == 0 {
				simEntries = simEntries[:0]
				simBytes = 0
				appliedLSN = 0
				truncFloor = 0
			} else {
				kept := simEntries[:0]
				var nextBytes int64
				for _, se := range simEntries {
					if se.lsn <= it.AnchorLSN {
						kept = append(kept, se)
						nextBytes += se.cost
					}
				}
				simEntries = kept
				simBytes = nextBytes
				if appliedLSN > it.AnchorLSN {
					appliedLSN = it.AnchorLSN
				}
				if truncFloor > it.AnchorLSN {
					truncFloor = it.AnchorLSN
				}
			}
		case shard.AdmitShardTruncate:
			effective := max(it.AnchorLSN, truncFloor)
			kept := simEntries[:0]
			var nextBytes int64
			for _, se := range simEntries {
				if se.lsn <= effective {
					kept = append(kept, se)
					nextBytes += se.cost
				}
			}
			simEntries = kept
			simBytes = nextBytes
		case shard.AdmitTermBarrier:
		case shard.AdmitEngineRecord:
			if it.LSN > 0 && it.LSN <= appliedLSN {
				continue
			}
			cost := runOverlayPayloadCost(len(it.Payload))
			if maxBytes > 0 && (cost > maxBytes || simBytes > maxBytes-cost) {
				return false, nil
			}
			if maxItems > 0 && len(simEntries)+1 > maxItems {
				return false, nil
			}
			simEntries = append(simEntries, simEntry{lsn: it.LSN, cost: cost})
			simBytes += cost
		}
	}
	return true, nil
}

// Add decodes payload ONCE into a pooled runOBuf (zero-copy 3-index views into
// buf.b), assigns a monotonic PartitionSeq, links into sp.overlay[runID], and
// enqueues into applyQ.
func (s *runOverlayStaging) Add(lsn uint64, payload []byte) error {
	return s.eng.addReplicatedOverlay(lsn, 0, payload)
}

func (e *Engine) addReplicatedOverlay(lsn uint64, explicitSeq partition.PartitionSeq, payload []byte) error {
	if lsn == 0 {
		return fmt.Errorf("%w: run overlay add requires lsn > 0", wal.ErrInvalidRecord)
	}
	if lsn <= e.applyQ.appliedLSN.Load() {
		return nil
	}
	rec, err := e.allocOverlayRec(payload, true, 1)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			e.releaseOverlayRec(rec)
		}
	}()

	term := uint64(0)
	if e.rt != nil {
		term = e.rt.Term()
	}
	d, err := decodeWALRecord(wal.Record{
		Type:    wal.RecRunOp,
		ShardID: e.shardID,
		Term:    term,
		LSN:     lsn,
		Payload: rec.payload,
	})
	if err != nil {
		return err
	}
	rec.lsn = lsn
	rec.decoded = d
	rec.subOp = d.subOp
	rec.runID = d.runID
	rec.flags = overlayFlagsForSubOp(d.subOp, &d)
	if d.subOp == runWALOpSaveStep {
		ss := d.payload.(*decodedWALSaveStep)
		rec.stepID = ss.StepID
		rec.stepData = ss.Data
	}

	hint := uint32(e.index.SprigFor(rec.runID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	sp, _, ok := e.index.tryLockSprig(rec.runID)
	if !ok {
		return ErrEngineClosed
	}
	defer sp.mu.Unlock()

	e.applyQ.mu.Lock()
	if lsn <= e.applyQ.appliedLSN.Load() {
		e.applyQ.mu.Unlock()
		return nil
	}
	if e.applyQ.tail != nil && lsn <= e.applyQ.tail.lsn {
		// Ignore duplicate LSN already queued in applyQ.
		e.applyQ.mu.Unlock()
		return nil
	}
	if explicitSeq.Valid() {
		rec.partSeq = explicitSeq
		e.partSeq.AdvanceFloor(explicitSeq)
	} else {
		seq, seqErr := e.partSeq.NextRange(1)
		if seqErr != nil {
			e.applyQ.mu.Unlock()
			return seqErr
		}
		rec.partSeq = seq
	}
	// Link into sp.overlay[runID] while holding both sp.mu [20] and applyQ.mu [26]
	// so no goroutine (Apply, Truncate, readers) can ever observe rec in applyQ
	// before rec is linked in sp.overlay.
	sp.linkOverlayLocked(rec)
	e.applyQ.enqueueLocked(rec)
	e.applyQ.mu.Unlock()
	committed = true
	return nil
}

// Truncate drops every uncommitted overlay record with lsn > afterLSN from
// applyQ, rewinds partSeq, unlinks each dropped rec from sp.overlay[runID],
// and releases its overlay reference.
func (s *runOverlayStaging) Truncate(afterLSN uint64) {
	s.eng.TruncateOverlay(afterLSN)
}

// Reset discards all staged overlay records and resets staging watermarks to
// baseLSN (used by RebuildFromWAL and RecShardReset).
func (s *runOverlayStaging) Reset(baseLSN uint64) {
	if !s.eng.inWALRecovery.Load() && (s.eng.rt == nil || !s.eng.rt.Rebuilding()) {
		s.eng.setCatchupColdFlushed(nil, 0)
	}
	s.eng.resetOverlayWithSeq(baseLSN, 0, false)
}

// Apply drains a bounded committed prefix (lsn <= min(upTo, committedLSN))
// from applyQ into RunIndex + off-heap slabs with atomic per-record visibility
// handoff under sp.mu.Lock().
func (s *runOverlayStaging) Apply(upTo uint64) shard.ApplyResult {
	return s.eng.ApplyOverlayUpTo(upTo)
}

// applyOverlayRec materializes one committed runOverlayRec into RunIndex +
// off-heap slabs and atomically unlinks it from sp.overlay[rec.runID] under
// the same sp.mu.Lock().
func (e *Engine) applyOverlayRec(ctx context.Context, rec *runOverlayRec, inRecovery bool) error {
	if e.catchupColdFlushedLSN != nil {
		if fLSN, ok := e.catchupColdFlushedLSN[rec.runID]; ok && rec.lsn <= fLSN {
			hint := uint32(e.index.SprigFor(rec.runID))
			e.lifecycleMu.RLock(hint)
			if !e.closed.Load() {
				if sp, _, ok := e.index.tryLockSprig(rec.runID); ok {
					sp.unlinkOverlayLocked(rec)
					sp.mu.Unlock()
				}
			}
			e.lifecycleMu.RUnlock(hint)
			return nil
		}
	}
	err := e.applyDecodedWALRecordWithOverlay(ctx, &rec.decoded, e.catchupColdFlushedLSN, inRecovery, false, rec)
	if err != nil {
		return err
	}
	// Safety net: if a deterministic replay no-op returned before hitting an
	// inline unlink (e.g., missing run on UpdateRecordMeta/SetPending), unlink
	// rec cleanly under sp.mu.
	if rec.inSprig.Load() {
		hint := uint32(e.index.SprigFor(rec.runID))
		e.lifecycleMu.RLock(hint)
		if !e.closed.Load() {
			if sp, _, ok := e.index.tryLockSprig(rec.runID); ok {
				sp.unlinkOverlayLocked(rec)
				sp.mu.Unlock()
			}
		}
		e.lifecycleMu.RUnlock(hint)
	}
	return nil
}

// --- Primary Write Path Overlay Helpers ---

// encodeWALSaveStepIntoBuf encodes a SaveStep WAL record directly into a
// pooled runOBuf without an intermediate heap byte slice, returning the buffer,
// the 3-index payload view, and the 3-index stepData view inside buf.b.
func encodeWALSaveStepIntoBuf(nowMS int64, id ulid.ULID, stepID string, data []byte, metadataSizeDelta int64, itemTag string) (*runOBuf, []byte, []byte, error) {
	if len(stepID) > math.MaxUint16 {
		return nil, nil, nil, fmt.Errorf("engine: string length %d exceeds uint16", len(stepID))
	}
	if uint64(len(data)) > math.MaxUint32 {
		return nil, nil, nil, fmt.Errorf("engine: byte slice length %d exceeds uint32", len(data))
	}
	if len(itemTag) > math.MaxUint16 {
		return nil, nil, nil, fmt.Errorf("engine: string length %d exceeds uint16", len(itemTag))
	}
	need := 2 + 8 + 16 + 2 + len(stepID) + 4 + len(data) + 8 + 2 + len(itemTag)
	buf := getRunBuf(need)
	b := buf.b[:0]
	b = append(b, runWALOpSaveStep, walPayloadVersion)
	b = appendUint64(b, uint64(nowMS))
	b = appendRunID(b, id)
	b = appendUint16(b, uint16(len(stepID)))
	b = append(b, stepID...)
	b = appendUint32(b, uint32(len(data)))
	dataOff := len(b)
	b = append(b, data...)
	dataEnd := len(b)
	b = appendUint64(b, uint64(metadataSizeDelta))
	b = appendUint16(b, uint16(len(itemTag)))
	b = append(b, itemTag...)
	buf.b = b
	n := len(b)
	payloadView := b[:n:n]
	var dataView []byte
	if dataEnd > dataOff {
		dataView = b[dataOff:dataEnd:dataEnd]
	}
	return buf, payloadView, dataView, nil
}

// encodeWALSaveStepOwned encodes a SaveStep WAL record directly into a single
// owned byte slice (zero extra copies, safe for shard.Runtime.StageWithHook
// ownership transfer to hooks/tail without pool aliasing).
func encodeWALSaveStepOwned(nowMS int64, id ulid.ULID, stepID string, data []byte, metadataSizeDelta int64, itemTag string) ([]byte, []byte, error) {
	if len(stepID) > math.MaxUint16 {
		return nil, nil, fmt.Errorf("engine: string length %d exceeds uint16", len(stepID))
	}
	if uint64(len(data)) > math.MaxUint32 {
		return nil, nil, fmt.Errorf("engine: byte slice length %d exceeds uint32", len(data))
	}
	if len(itemTag) > math.MaxUint16 {
		return nil, nil, fmt.Errorf("engine: string length %d exceeds uint16", len(itemTag))
	}
	need := 2 + 8 + 16 + 2 + len(stepID) + 4 + len(data) + 8 + 2 + len(itemTag)
	b := make([]byte, 0, need)
	b = append(b, runWALOpSaveStep, walPayloadVersion)
	b = appendUint64(b, uint64(nowMS))
	b = appendRunID(b, id)
	b = appendUint16(b, uint16(len(stepID)))
	b = append(b, stepID...)
	b = appendUint32(b, uint32(len(data)))
	dataOff := len(b)
	b = append(b, data...)
	dataEnd := len(b)
	b = appendUint64(b, uint64(metadataSizeDelta))
	b = appendUint16(b, uint16(len(itemTag)))
	b = append(b, itemTag...)
	n := len(b)
	payloadView := b[:n:n]
	var dataView []byte
	if dataEnd > dataOff {
		dataView = b[dataOff:dataEnd:dataEnd]
	}
	return payloadView, dataView, nil
}

// primaryOverlayStageResult holds the staged handle and finish closure for one
// primary mutation staged into runOverlay under sp.mu.
type primaryOverlayStageResult struct {
	lsn          uint64
	seq          partition.PartitionSeq
	stripe       uint32
	st           shard.Staged
	hostFinishFn func(context.Context) error
}

// stageOverlayRecLocked stages rec into shard.Runtime (or PartitionHost) under
// sp.mu [20] -> PartGroupStageOrder [21] -> RuntimeStage [22] -> PartGroupApplyQ [26],
// then links rec into sp.overlay[rec.runID] while still holding sp.mu [20].
//
// On error, rec is NOT linked into applyQ or sp.overlay, and the caller must
// drop BOTH the overlay ref and its own caller ref (or let cleanup handle it).
func (e *Engine) stageOverlayRecLocked(
	ctx context.Context,
	sp *indexSprig,
	rec *runOverlayRec,
	bypassAdmission bool,
) (primaryOverlayStageResult, bool, error) {
	stripe := uint32(e.index.SprigFor(rec.runID))

	if e.partHost != nil {
		var stagedInQ bool
		lsn, seq, _, finishFn, err := e.partHost.StageOp(ctx, rec.payload, bypassAdmission, func(assignedLSN uint64, assignedSeq partition.PartitionSeq) error {
			rec.lsn = assignedLSN
			rec.partSeq = assignedSeq
			rec.decoded.rec.LSN = assignedLSN
			e.applyQ.mu.Lock()
			if assignedSeq.Valid() {
				e.partSeq.AdvanceFloor(assignedSeq)
			}
			// sp.mu [20] is already held and linkOverlayLocked takes zero locks;
			// linking before applyQ.mu.Unlock() ensures applyQ <-> sp.overlay
			// bijection holds atomically even if StageOp fails after onStaged.
			sp.linkOverlayLocked(rec)
			e.applyQ.enqueueLocked(rec)
			e.applyQ.mu.Unlock()
			stagedInQ = true
			return nil
		})
		if err != nil {
			return primaryOverlayStageResult{}, stagedInQ, err
		}
		return primaryOverlayStageResult{
			lsn:          lsn,
			seq:          seq,
			stripe:       stripe,
			hostFinishFn: finishFn,
		}, true, nil
	}

	if e.rt == nil {
		return primaryOverlayStageResult{}, false, ErrEngineClosed
	}

	e.stageOrderMu.Lock()
	var stagedInQ bool
	onStaged := func(id shard.RecordID) error {
		rec.lsn = id.LSN
		rec.decoded.rec.LSN = id.LSN
		rec.decoded.rec.Term = id.Term
		e.applyQ.mu.Lock()
		seq, seqErr := e.partSeq.NextRange(1)
		if seqErr != nil {
			e.applyQ.mu.Unlock()
			return seqErr
		}
		rec.partSeq = seq
		// Link into sp.overlay[rec.runID] while holding both sp.mu [20] and
		// applyQ.mu [26] so neither Apply, Truncate, nor readers can ever
		// observe rec in applyQ before sp.overlay.
		sp.linkOverlayLocked(rec)
		e.applyQ.enqueueLocked(rec)
		e.applyQ.mu.Unlock()
		stagedInQ = true
		return nil
	}
	var (
		st  shard.Staged
		err error
	)
	if bypassAdmission {
		st, err = e.rt.StageWithHookBypassAdmission(rec.payload, onStaged)
	} else {
		st, err = e.rt.StageWithHook(rec.payload, onStaged)
	}
	e.stageOrderMu.Unlock()
	if err != nil {
		return primaryOverlayStageResult{}, stagedInQ, mapRunShardErr(err)
	}

	return primaryOverlayStageResult{
		lsn:    st.ID.LSN,
		seq:    rec.partSeq,
		stripe: stripe,
		st:     st,
	}, true, nil
}

// finishOverlayRec awaits commit visibility off-lock (releasing lifecycleMu
// across rt.Finish / PartitionHost finish) and re-acquires lifecycleMu via
// panic-safe defer before returning.
func (e *Engine) finishOverlayRec(ctx context.Context, res primaryOverlayStageResult, mut *mutationTelemetry) error {
	e.maybeKickPressureMaint()
	if e.partHost != nil {
		if res.hostFinishFn == nil {
			return nil
		}
		e.lifecycleMu.RUnlock(res.stripe)
		defer e.lifecycleMu.RLock(res.stripe)
		return res.hostFinishFn(ctx)
	}
	if !e.hasWAL() || res.lsn == 0 {
		return nil
	}
	if e.rt.CommitTracking() && !e.hasReplicationHookOrObserver() {
		return fmt.Errorf("%w: %w", ErrMutationOutcomeUnknown, ErrFenced)
	}
	finishCtx := ctx
	if e.commitWaitEnabled.Load() {
		finishCtx = postCommitContext(ctx, mut)
	}
	e.lifecycleMu.RUnlock(res.stripe)
	defer e.lifecycleMu.RLock(res.stripe)
	err := e.rt.Finish(finishCtx, res.st)
	if err != nil {
		// If the observer/hook halted the local WAL without returning
		// wal.ErrWALHalted, probing UnhealthyError() closes Runtime.HealthCh()
		// so parked commit waiters wake immediately.
		_ = e.rt.UnhealthyError()
	}
	return mapRunShardErr(err)
}

func (e *Engine) overlayCommittedLSN() uint64 {
	if e.applyQ == nil {
		return 0
	}
	return e.applyQ.committedLSN.Load()
}

func (e *Engine) overlayResetGen() uint64 {
	if e.partHost != nil {
		return e.partHost.ResetGen()
	}
	if e.rt != nil {
		return e.rt.ResetGen()
	}
	return 0
}

func (e *Engine) waitOverlayCommittedSinceReset(ctx context.Context, hint uint32, sp *indexSprig, waitLSN, resetGen uint64) error {
	sp.mu.Unlock()
	e.lifecycleMu.RUnlock(hint)
	sim.BuggifyYield("record.mutation.before_commit_wait")
	var err error
	if e.partHost != nil {
		err = e.partHost.WaitCommitted(ctx, waitLSN, resetGen)
	} else {
		err = e.waitSlotLSNCommitted(ctx, waitLSN, resetGen)
	}
	e.lifecycleMu.RLock(hint)
	if err != nil {
		return err
	}
	if e.closed.Load() {
		return ErrEngineClosed
	}
	if e.partHost != nil {
		if e.partHost.IsFenced() {
			return ErrFenced
		}
		if uErr := e.partHost.UnhealthyError(); uErr != nil {
			return uErr
		}
	} else if e.isFenced() {
		return ErrFenced
	}
	return nil
}

// --- Per-Op Uncommitted Conflict Checkers (Commutativity Matrix) ---

// waitLSNForSaveStep returns the highest uncommitted LSN in chain that
// conflicts with AppendItem(stepID, len(data)), or 0 when SaveStep can
// pipeline concurrently with all uncommitted ops on the same run.
func waitLSNForSaveStep(chain *runOverlayChain, committed uint64, stepID string, baseStateSize int64, dataLen int) uint64 {
	if chain == nil || chain.tail == nil || chain.tail.lsn <= committed {
		return 0
	}
	var waitLSN uint64
	if chain.structCount > 0 || chain.pendingMutCount > 0 || chain.inboxOpCount > 0 {
		for cur := chain.tail; cur != nil && cur.lsn > committed; cur = cur.runPrev {
			if cur.flags&(ovFlagStructural|ovFlagPendingMut|ovFlagInboxOp) != 0 {
				waitLSN = cur.lsn
				break
			}
		}
	}
	if dup := chain.findSaveStepLocked(stepID); dup != nil && dup.lsn > committed && dup.lsn > waitLSN {
		waitLSN = dup.lsn
	}
	// Conservative StateSize uint32 overflow check across all overlay SaveSteps.
	if waitLSN == 0 {
		total := baseStateSize + int64(dataLen)
		var maxUncommStep uint64
		for cur := chain.head; cur != nil; cur = cur.runNext {
			if cur.flags&ovFlagSaveStep != 0 {
				total += int64(len(cur.stepData))
				if cur.lsn > committed && cur.lsn > maxUncommStep {
					maxUncommStep = cur.lsn
				}
			}
		}
		if total > math.MaxUint32 && maxUncommStep > 0 {
			waitLSN = maxUncommStep
		}
	}
	return waitLSN
}

// waitLSNForStructuralOnly waits ONLY on uncommitted structural ops
// (Create/Delete/Migrate). Used by UpdateRecordMeta, IncrementMetaSize, SetPending.
func waitLSNForStructuralOnly(chain *runOverlayChain, committed uint64) uint64 {
	if chain == nil || chain.structCount == 0 || chain.tail == nil || chain.tail.lsn <= committed {
		return 0
	}
	for cur := chain.tail; cur != nil && cur.lsn > committed; cur = cur.runPrev {
		if cur.flags&ovFlagStructural != 0 {
			return cur.lsn
		}
	}
	return 0
}

// waitLSNForAnyUncommitted waits on any uncommitted op in chain.
// Used by CreateRecord and MigrateRecord.
func waitLSNForAnyUncommitted(chain *runOverlayChain, committed uint64) uint64 {
	if chain == nil || chain.tail == nil || chain.tail.lsn <= committed {
		return 0
	}
	return chain.tail.lsn
}

// waitLSNForDeferOp waits on uncommitted structural ops or uncommitted DeferOps.
func waitLSNForDeferOp(chain *runOverlayChain, committed uint64) uint64 {
	if chain == nil || (chain.structCount == 0 && chain.deferOpCount == 0) || chain.tail == nil || chain.tail.lsn <= committed {
		return 0
	}
	for cur := chain.tail; cur != nil && cur.lsn > committed; cur = cur.runPrev {
		if cur.flags&(ovFlagStructural|ovFlagDeferOp) != 0 {
			return cur.lsn
		}
	}
	return 0
}

// waitLSNForInboxOp waits on uncommitted structural, InboxOp, SaveStep, or SetPending ops.
func waitLSNForInboxOp(chain *runOverlayChain, committed uint64) uint64 {
	if chain == nil || chain.tail == nil || chain.tail.lsn <= committed {
		return 0
	}
	for cur := chain.tail; cur != nil && cur.lsn > committed; cur = cur.runPrev {
		if cur.flags&(ovFlagStructural|ovFlagInboxOp|ovFlagSaveStep|ovFlagPendingMut) != 0 {
			return cur.lsn
		}
	}
	return 0
}

// --- Deterministic Committed Overlay Folding (Reads + Primary Write Validation) ---

// overlayRunModel is a self-contained logical snapshot of one run used to fold
// committed overlay entries deterministically on top of RunIndex (or a committed
// Create/Migrate in the overlay) for both Reads and Primary Write Validation.
type overlayRunModel struct {
	live            bool
	tombstoned      bool
	tombTouchSec    uint32
	gen             uint32
	meta            record.RecordMeta
	events          [][]byte
	items           map[string][]byte // saved step outputs ONLY (not wrapped inputs)
	itemInputs      map[string][]byte
	order           []string
	pending         []string
	subRecords      []record.SubRecord
	deferAggBytes   uint32
	mailbox         *storedMailboxState
	idemInfo        runIdemInfo
}

func (m *overlayRunModel) toSections(mask record.SectionMask, runLSN uint64) record.RecordSections {
	snap := record.RecordSections{RunLSN: runLSN}
	if mask == 0 {
		return snap
	}
	if mask&record.SectionMeta != 0 {
		rm := m.meta
		if len(rm.Body) > 0 {
			rm.Body = bytes.Clone(rm.Body)
		}
		snap.Meta = rm
	}
	if mask&record.SectionEvents != 0 {
		evts := make([][]byte, len(m.events))
		for i, raw := range m.events {
			evts[i] = bytes.Clone(raw)
		}
		snap.Events = evts
	}
	if mask&record.SectionItems != 0 {
		merged := make(map[string][]byte, len(m.itemInputs)+len(m.items))
		for k, rawIn := range m.itemInputs {
			inBytes := rawIn
			if len(inBytes) == 0 {
				inBytes = []byte("null")
			}
			wrapped := make([]byte, 0, len(inBytes)+10)
			wrapped = append(wrapped, `{"input":`...)
			wrapped = append(wrapped, inBytes...)
			wrapped = append(wrapped, '}')
			merged[k] = wrapped
		}
		for k, v := range m.items {
			merged[k] = bytes.Clone(v)
		}
		snap.Items = merged
	}
	if mask&record.SectionItemInputs != 0 {
		inputs := make(map[string][]byte, len(m.itemInputs))
		for k, v := range m.itemInputs {
			inputs[k] = bytes.Clone(v)
		}
		snap.ItemInputs = inputs
	}
	if mask&record.SectionOrder != 0 {
		if len(m.order) == 0 {
			snap.Order = []string{}
		} else {
			snap.Order = append([]string(nil), m.order...)
		}
	}
	if mask&record.SectionPending != 0 {
		if len(m.pending) == 0 {
			snap.Pending = []string{}
		} else {
			snap.Pending = append([]string(nil), m.pending...)
		}
	}
	if mask&record.SectionSubRecords != 0 && len(m.subRecords) > 0 {
		subs := make([]record.SubRecord, len(m.subRecords))
		for i, sr := range m.subRecords {
			subs[i] = record.SubRecord{
				Key:     sr.Key,
				Label:   sr.Label,
				Status:  sr.Status,
				Meta:    bytes.Clone(sr.Meta),
				Payload: bytes.Clone(sr.Payload),
			}
		}
		snap.SubRecords = subs
	}
	if mask&record.SectionSubRecordsMeta != 0 && len(m.subRecords) > 0 {
		sm := make([]record.SubRecordMeta, len(m.subRecords))
		for i, sr := range m.subRecords {
			var metaCopy []byte
			if len(sr.Meta) > 0 {
				metaCopy = bytes.Clone(sr.Meta)
			}
			sm[i] = record.SubRecordMeta{
				Key:     sr.Key,
				Label:   sr.Label,
				Status:  sr.Status,
				HasMeta: len(metaCopy) > 0,
				Meta:    metaCopy,
			}
		}
		snap.SubRecordsMeta = sm
	}
	if mask&record.SectionMailboxWaits != 0 && m.mailbox != nil {
		snap.MailboxWaits = storedMailboxToWaitSet(m.mailbox)
	}
	return snap
}

func (m *overlayRunModel) removePending(ids ...string) {
	if len(m.pending) == 0 || len(ids) == 0 {
		return
	}
	next := m.pending[:0]
	for _, p := range m.pending {
		drop := false
		for _, rid := range ids {
			if rid != "" && p == rid {
				drop = true
				break
			}
		}
		if !drop {
			next = append(next, p)
		}
	}
	m.pending = next
}

func (m *overlayRunModel) isPending(id string) bool {
	for _, p := range m.pending {
		if p == id {
			return true
		}
	}
	return false
}

func (m *overlayRunModel) mailboxCut(mailbox, seen string, maxCount *int) string {
	if mailbox == "" || m.mailbox == nil || len(m.mailbox.ItemTags) == 0 {
		return ""
	}
	if maxCount != nil && *maxCount <= 0 {
		return ""
	}
	afterSeen := seen == ""
	var (
		cut   string
		count int
	)
	for _, sid := range m.order {
		if !afterSeen {
			if sid == seen {
				afterSeen = true
			}
			continue
		}
		if m.mailbox.ItemTags[sid] != mailbox {
			continue
		}
		cut = sid
		count++
		if maxCount != nil && count >= *maxCount {
			break
		}
	}
	return cut
}

func (m *overlayRunModel) applyRec(r *runOverlayRec) {
	switch r.subOp {
	case runWALOpCreate:
		dec := r.decoded.payload.(*decodedWALCreateRun)
		req := dec.Req
		evts := make([][]byte, len(req.Events))
		for i, raw := range req.Events {
			evts[i] = bytes.Clone(raw)
		}
		eventSize := req.EventSize
		if eventSize <= 0 {
			for _, raw := range evts {
				eventSize += len(raw)
			}
		}
		stateSize := int64(eventSize)
		inputs := make(map[string][]byte, len(req.ItemInputs))
		for _, it := range req.ItemInputs {
			if prev, dup := inputs[it.ID]; dup {
				stateSize -= int64(len(prev))
			}
			inputs[it.ID] = bytes.Clone(it.Data)
			stateSize += int64(len(it.Data))
		}
		items := make(map[string][]byte, len(req.Items))
		order := make([]string, 0, len(req.Items))
		mb := newStoredMailboxState()
		for _, it := range req.Items {
			if prev, dup := items[it.ID]; dup {
				stateSize -= int64(len(prev))
				items[it.ID] = bytes.Clone(it.Data)
				stateSize += int64(len(it.Data))
				if it.Tag != "" {
					mb.ItemTags[it.ID] = it.Tag
				}
				continue
			}
			if prevIn, hadIn := inputs[it.ID]; hadIn {
				stateSize -= int64(len(prevIn))
			}
			items[it.ID] = bytes.Clone(it.Data)
			order = append(order, it.ID)
			stateSize += int64(len(it.Data))
			if it.Tag != "" {
				mb.ItemTags[it.ID] = it.Tag
			}
		}
		if stateSize < 0 {
			stateSize = 0
		}
		meta := req.Meta
		meta.ID = req.ID
		meta.Body = bytes.Clone(req.Meta.Body)
		meta.EventSize = eventSize
		meta.StateSize = int(stateSize)
		meta.StepCount = len(items)

		m.live = true
		m.tombstoned = false
		m.tombTouchSec = 0
		m.gen = dec.Generation
		if m.gen == 0 {
			m.gen = 1
		}
		m.meta = meta
		m.events = evts
		m.items = items
		m.itemInputs = inputs
		m.order = order
		m.pending = nil
		m.subRecords = nil
		m.deferAggBytes = 0
		m.mailbox = mb
		m.idemInfo = runIdemInfo{
			localKeys:       append([]record.Key128(nil), req.Keys.LocalKeys...),
			globalKey:       req.Keys.GlobalKey,
			idemExpiresAtMS: dec.IdemExpiresAtMS,
		}

	case runWALOpMigrateRun:
		dec := r.decoded.payload.(*decodedWALMigrateRun)
		req := dec.Req
		prevRoute := m.meta.QueueRoutingKey
		evts := make([][]byte, len(req.Events))
		for i, raw := range req.Events {
			evts[i] = bytes.Clone(raw)
		}
		normEventSize := req.EventSize
		if normEventSize <= 0 {
			for _, raw := range evts {
				normEventSize += len(raw)
			}
		}
		inputs := make(map[string][]byte, len(req.ItemInputs))
		for _, it := range req.ItemInputs {
			inputs[it.ID] = bytes.Clone(it.Data)
		}
		items := make(map[string][]byte, len(req.Items))
		mb := newStoredMailboxState()
		for _, it := range req.Items {
			items[it.ID] = bytes.Clone(it.Data)
			if it.Tag != "" {
				mb.ItemTags[it.ID] = it.Tag
			}
		}
		for _, w := range req.MailboxWaits.Waits {
			mb.Waits[w.Mailbox] = cloneMailboxWait(w)
		}
		for _, c := range req.MailboxWaits.Closed {
			mb.Closed[c] = "1"
		}
		for _, a := range req.MailboxWaits.Answered {
			mb.Answered[mailboxAnswerKey(a.Mailbox, a.WaitID)] = a
		}
		computedStateSize := int64(normEventSize)
		for k, v := range inputs {
			if _, hasOut := items[k]; !hasOut {
				computedStateSize += int64(len(v))
			}
		}
		for _, v := range items {
			computedStateSize += int64(len(v))
		}
		eventSize := req.Meta.EventSize
		if eventSize == 0 && len(evts) > 0 {
			eventSize = normEventSize
		}
		stepCount := req.Meta.StepCount
		if stepCount == 0 && len(items) > 0 {
			stepCount = len(items)
		}
		stateSize := req.Meta.StateSize
		if stateSize == 0 && (len(evts) > 0 || len(items) > 0 || len(inputs) > 0) {
			stateSize = int(computedStateSize)
		}
		meta := req.Meta
		meta.ID = req.ID
		meta.Body = bytes.Clone(req.Meta.Body)
		meta.EventSize = eventSize
		meta.StateSize = stateSize
		meta.StepCount = stepCount
		if meta.QueueRoutingKey == ([16]byte{}) && prevRoute != ([16]byte{}) {
			meta.QueueRoutingKey = prevRoute
		}

		var subs []record.SubRecord
		var agg uint32
		if len(req.SubRecords) > 0 {
			subs = make([]record.SubRecord, len(req.SubRecords))
			for i, sr := range req.SubRecords {
				subs[i] = record.SubRecord{
					Key:     sr.Key,
					Label:   sr.Label,
					Status:  sr.Status,
					Meta:    bytes.Clone(sr.Meta),
					Payload: bytes.Clone(sr.Payload),
				}
				agg += uint32(len(sr.Payload))
			}
			sort.Slice(subs, func(i, j int) bool { return subs[i].Key < subs[j].Key })
		}

		m.live = true
		m.tombstoned = false
		m.tombTouchSec = 0
		m.gen = dec.Generation
		if m.gen == 0 {
			m.gen = 1
		}
		m.meta = meta
		m.events = evts
		m.items = items
		m.itemInputs = inputs
		m.order = append([]string(nil), req.Order...)
		m.pending = append([]string(nil), req.Pending...)
		m.subRecords = subs
		m.deferAggBytes = agg
		m.mailbox = mb
		m.idemInfo = runIdemInfo{
			localKeys:       append([]record.Key128(nil), req.Keys.LocalKeys...),
			globalKey:       req.Keys.GlobalKey,
			prevKeys:        dec.Idem.prevKeys,
			idemExpiresAtMS: dec.Idem.expiresAtMS,
			isMigrated:      true,
		}

	case runWALOpDeleteRun:
		dec := r.decoded.payload.(*decodedWALDeleteRun)
		m.live = false
		m.tombstoned = true
		m.tombTouchSec = uint32(max(dec.NowMS/1000, 0))
		nextGen := m.gen + 1
		if nextGen == 0 {
			nextGen = 1
		}
		if dec.Generation > nextGen {
			nextGen = dec.Generation
		}
		m.gen = nextGen
		m.events = nil
		m.items = nil
		m.itemInputs = nil
		m.order = nil
		m.pending = nil
		m.subRecords = nil
		m.deferAggBytes = 0
		m.mailbox = nil

	case runWALOpUpdateMeta:
		if !m.live {
			return
		}
		dec := r.decoded.payload.(*decodedWALUpdateMeta)
		p := dec.Patch
		if p.AuxVersion != nil {
			m.meta.AuxVersion = *p.AuxVersion
		}
		if p.UserFlagsMask != 0 {
			m.meta.UserFlags = (m.meta.UserFlags &^ p.UserFlagsMask) | (p.UserFlagsVal & p.UserFlagsMask)
		}
		if p.StartedAtMS != nil && !m.meta.StartedAtSet {
			m.meta.StartedAtMS = *p.StartedAtMS
			m.meta.StartedAtSet = true
		}
		if p.ReplaceBody {
			m.meta.Body = bytes.Clone(p.Body)
		}
		m.gen++
		if m.gen == 0 {
			m.gen = 1
		}

	case runWALOpIncrementMetaSize:
		if !m.live {
			return
		}
		dec := r.decoded.payload.(*decodedWALIncrementMetaSize)
		m.meta.MetaSize += dec.Delta
		m.gen++
		if m.gen == 0 {
			m.gen = 1
		}

	case runWALOpSaveStep:
		if !m.live {
			return
		}
		dec := r.decoded.payload.(*decodedWALSaveStep)
		if _, exists := m.items[dec.StepID]; exists {
			return
		}
		deltaSize := int64(len(dec.Data))
		if prevIn, hadIn := m.itemInputs[dec.StepID]; hadIn {
			deltaSize -= int64(len(prevIn))
		}
		nextStateSize := int64(m.meta.StateSize) + deltaSize
		if nextStateSize < 0 {
			nextStateSize = 0
		} else if nextStateSize > math.MaxUint32 {
			return
		}
		if m.items == nil {
			m.items = make(map[string][]byte)
		}
		m.items[dec.StepID] = bytes.Clone(dec.Data)
		m.order = append(m.order, dec.StepID)
		m.meta.StateSize = int(nextStateSize)
		m.meta.StepCount++
		if dec.MetadataSizeDelta > 0 {
			m.meta.MetaSize += dec.MetadataSizeDelta
		}
		m.removePending(dec.StepID)
		if dec.ItemTag != "" {
			if m.mailbox == nil {
				m.mailbox = newStoredMailboxState()
			}
			m.mailbox.ItemTags[dec.StepID] = dec.ItemTag
		}
		m.gen++
		if m.gen == 0 {
			m.gen = 1
		}

	case runWALOpSavePending:
		if !m.live {
			return
		}
		dec := r.decoded.payload.(*decodedWALSavePending)
		if len(dec.Pending) == 0 {
			m.pending = nil
		} else {
			m.pending = append([]string(nil), dec.Pending...)
		}
		m.gen++
		if m.gen == 0 {
			m.gen = 1
		}

	case runWALOpDeferOp:
		if !m.live {
			return
		}
		dec := r.decoded.payload.(*decodedWALSubRecordOp)
		switch dec.SubOp {
		case subRecSubPut:
			req := dec.PutReq
			sr := req.Record
			for i := range m.subRecords {
				if m.subRecords[i].Key == sr.Key {
					return
				}
			}
			if req.MaxCount > 0 && len(m.subRecords) >= req.MaxCount {
				return
			}
			if len(sr.Payload) > 0 && req.MaxAggPayload > 0 && int64(m.deferAggBytes)+int64(len(sr.Payload)) > req.MaxAggPayload {
				if !req.RejectOnOverflow {
					return
				}
				m.subRecords = append(m.subRecords, record.SubRecord{
					Label:  sr.Label,
					Key:    sr.Key,
					Status: req.OverflowStatus,
				})
				m.gen++
				if m.gen == 0 {
					m.gen = 1
				}
				return
			}
			if len(m.subRecords) >= math.MaxUint16 {
				return
			}
			m.subRecords = append(m.subRecords, record.SubRecord{
				Key:     sr.Key,
				Label:   sr.Label,
				Status:  sr.Status,
				Meta:    bytes.Clone(sr.Meta),
				Payload: bytes.Clone(sr.Payload),
			})
			m.deferAggBytes += uint32(len(sr.Payload))
			m.gen++
			if m.gen == 0 {
				m.gen = 1
			}

		case subRecSubSetStatus:
			for i := range m.subRecords {
				if m.subRecords[i].Key == dec.Key {
					m.subRecords[i].Status = dec.Status
					if dec.DropPayload {
						plen := uint32(len(m.subRecords[i].Payload))
						m.subRecords[i].Payload = nil
						if m.deferAggBytes >= plen {
							m.deferAggBytes -= plen
						} else {
							m.deferAggBytes = 0
						}
					}
					m.gen++
					if m.gen == 0 {
						m.gen = 1
					}
					break
				}
			}
		}

	case runWALOpInboxOp:
		if !m.live {
			return
		}
		if m.mailbox == nil {
			m.mailbox = newStoredMailboxState()
		}
		dec := r.decoded.payload.(*decodedWALMailboxOp)
		switch dec.SubOp {
		case mailboxSubSaveItem:
			req := dec.Append
			if _, isClosed := m.mailbox.Closed[req.Mailbox]; isClosed {
				return
			}
			if existing, exists := m.items[req.ItemID]; exists {
				if !bytes.Equal(existing, req.Value) {
					return
				}
			} else {
				if req.MaxItems > 0 && m.meta.StepCount >= req.MaxItems {
					return
				}
				if req.MaxStateSize > 0 && m.meta.StateSize+len(req.Value) > req.MaxStateSize {
					return
				}
				if uint64(m.meta.StateSize)+uint64(len(req.Value)) > math.MaxUint32 {
					return
				}
				if m.items == nil {
					m.items = make(map[string][]byte)
				}
				m.items[req.ItemID] = bytes.Clone(req.Value)
				m.order = append(m.order, req.ItemID)
				m.meta.StepCount++
				m.meta.StateSize += len(req.Value)
				if req.ItemTag != "" {
					m.mailbox.ItemTags[req.ItemID] = req.ItemTag
				}
			}
			wait, hasWait := m.mailbox.Waits[req.Mailbox]
			if hasWait {
				if wait.Batch != nil {
					cut := m.mailboxCut(req.Mailbox, wait.SeenItemID, wait.Batch.Max)
					if cut != "" {
						if _, cutExists := m.items[wait.WaitID]; !cutExists {
							val := encodeMailboxCutValue(cut)
							if uint64(m.meta.StateSize)+uint64(len(val)) <= math.MaxUint32 {
								m.items[wait.WaitID] = val
								m.order = append(m.order, wait.WaitID)
								m.meta.StepCount++
								m.meta.StateSize += len(val)
							}
						}
						m.removePending(wait.WaitID)
					}
				} else {
					one := 1
					if cut := m.mailboxCut(req.Mailbox, wait.SeenItemID, &one); cut != "" {
						m.removePending(wait.WaitID)
					}
				}
			}
			m.gen++
			if m.gen == 0 {
				m.gen = 1
			}

		case mailboxSubRecordWait:
			wait := dec.Wait
			if _, isClosed := m.mailbox.Closed[wait.Mailbox]; isClosed {
				m.removePending(wait.WaitID)
				m.gen++
				if m.gen == 0 {
					m.gen = 1
				}
				return
			}
			if wait.RequirePending && !m.isPending(wait.WaitID) {
				return
			}
			m.mailbox.Waits[wait.Mailbox] = cloneMailboxWait(wait)
			if wait.Batch != nil {
				cut := m.mailboxCut(wait.Mailbox, wait.SeenItemID, wait.Batch.Max)
				if cut == "" && wait.Batch.Unread {
					cut = m.mailboxCut(wait.Mailbox, "", nil)
				}
				if wait.Batch.Drain || wait.Batch.Unread || cut != "" {
					if _, cutExists := m.items[wait.WaitID]; !cutExists {
						val := encodeMailboxCutValue(cut)
						if uint64(m.meta.StateSize)+uint64(len(val)) <= math.MaxUint32 {
							if m.items == nil {
								m.items = make(map[string][]byte)
							}
							m.items[wait.WaitID] = val
							m.order = append(m.order, wait.WaitID)
							m.meta.StepCount++
							m.meta.StateSize += len(val)
						}
					}
					m.removePending(wait.WaitID)
				}
			} else {
				one := 1
				if first := m.mailboxCut(wait.Mailbox, wait.SeenItemID, &one); first != "" {
					m.mailbox.Answered[mailboxAnswerKey(wait.Mailbox, wait.WaitID)] = record.MailboxAnswer{
						Mailbox: wait.Mailbox,
						WaitID:  wait.WaitID,
						ItemID:  first,
					}
					m.removePending(wait.WaitID)
				}
			}
			m.gen++
			if m.gen == 0 {
				m.gen = 1
			}

		case mailboxSubTimeoutWait:
			wait, exists := m.mailbox.Waits[dec.Mailbox]
			if !exists || wait.WaitID != dec.WaitID {
				return
			}
			if _, saved := m.items[dec.WaitID]; !saved {
				if uint64(m.meta.StateSize)+uint64(len(dec.Data)) <= math.MaxUint32 {
					if m.items == nil {
						m.items = make(map[string][]byte)
					}
					m.items[dec.WaitID] = bytes.Clone(dec.Data)
					m.order = append(m.order, dec.WaitID)
					m.meta.StepCount++
					m.meta.StateSize += len(dec.Data)
				}
			}
			m.removePending(dec.WaitID)
			m.gen++
			if m.gen == 0 {
				m.gen = 1
			}

		case mailboxSubClose:
			closing := dec.Closing
			if _, saved := m.items[closing.ItemID]; !saved {
				cut := m.mailboxCut(closing.Mailbox, "", nil)
				val := encodeMailboxCutValue(cut)
				if uint64(m.meta.StateSize)+uint64(len(val)) <= math.MaxUint32 {
					if m.items == nil {
						m.items = make(map[string][]byte)
					}
					m.items[closing.ItemID] = val
					m.order = append(m.order, closing.ItemID)
					m.meta.StepCount++
					m.meta.StateSize += len(val)
				}
			}
			m.mailbox.Closed[closing.Mailbox] = closing.ItemID
			if wait, hasWait := m.mailbox.Waits[closing.Mailbox]; hasWait {
				m.removePending(closing.ItemID, wait.WaitID)
			} else {
				m.removePending(closing.ItemID)
			}
			m.gen++
			if m.gen == 0 {
				m.gen = 1
			}

		case mailboxSubDeleteWait:
			delete(m.mailbox.Answered, mailboxAnswerKey(dec.Mailbox, dec.WaitID))
			if wait, exists := m.mailbox.Waits[dec.Mailbox]; exists && wait.WaitID == dec.WaitID {
				delete(m.mailbox.Waits, dec.Mailbox)
			}
			m.gen++
			if m.gen == 0 {
				m.gen = 1
			}
		}
	}
}

func (e *Engine) setCatchupColdFlushed(m map[ulid.ULID]uint64, maxFlushed uint64) {
	e.catchupColdFlushedLSN = m
	e.catchupColdMaxFlushedLSN = maxFlushed
	if len(m) == 0 {
		e.catchupColdFlushedPtr.Store(nil)
		return
	}
	cp := m
	e.catchupColdFlushedPtr.Store(&cp)
}

func (e *Engine) catchupColdFlushedForRun(id ulid.ULID) uint64 {
	mp := e.catchupColdFlushedPtr.Load()
	if mp == nil {
		return 0
	}
	return (*mp)[id]
}

// collectCommittedOverlayLocked gathers all recs in sp.overlay[id] with lsn <= c
// (skipping any records already covered by a fuzzy-installed cold run) into dst,
// returning the slice and the index of the last structural op (-1 if none).
func (e *Engine) collectCommittedOverlayLocked(sp *indexSprig, id ulid.ULID, c uint64, dst []*runOverlayRec) (recs []*runOverlayRec, lastStruct int) {
	lastStruct = -1
	if sp.overlay == nil {
		return dst[:0], -1
	}
	chain := sp.overlay[id]
	if chain == nil || chain.head == nil || chain.head.lsn > c {
		return dst[:0], -1
	}
	skipUpTo := e.catchupColdFlushedForRun(id)
	recs = dst[:0]
	for cur := chain.head; cur != nil && cur.lsn <= c; cur = cur.runNext {
		if skipUpTo > 0 && cur.lsn <= skipUpTo {
			continue
		}
		if cur.flags&ovFlagStructural != 0 {
			lastStruct = len(recs)
		}
		recs = append(recs, cur)
	}
	return recs, lastStruct
}

// loadBaseModelFromHotLocked builds an overlayRunModel from a live TierHot
// (or first-time TierFlushing) entry while holding sp.mu (RLock or Lock).
func (e *Engine) loadBaseModelFromHotLocked(ent *RunIndexEntry, hint uint32) (*overlayRunModel, error) {
	headH, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}
	rm, err := e.loadRecordMetaLocked(headChunk, &hdr, hint)
	if err != nil {
		return nil, err
	}
	evts, err := e.loadEventsLocked(headH, hint)
	if err != nil {
		return nil, err
	}
	var inputs map[string][]byte
	if hdr.StepInputsHandle != InvalidHandle {
		buf, err := readBlobChain(e.alloc, hdr.StepInputsHandle, hint)
		if err != nil {
			return nil, err
		}
		inputs, err = decodeStepInputs(buf)
		if err != nil {
			return nil, err
		}
	}
	items := make(map[string][]byte, min(int(hdr.StepCount), 1024))
	if hdr.InlineStepsLen > 0 {
		if err := loadAllInlineSteps(headChunk, &hdr, items); err != nil {
			return nil, err
		}
	} else if hdr.StepHeadHandle != InvalidHandle {
		if err := loadAllStepsFromChain(e.alloc, hdr.StepHeadHandle, items, hint); err != nil {
			return nil, err
		}
	}
	order, err := e.readStackFromHeadLocked(headChunk, &hdr, hint)
	if err != nil {
		return nil, err
	}
	pending, err := e.readPendingLocked(headChunk, &hdr, hint)
	if err != nil {
		return nil, err
	}
	subs, err := e.loadSubRecordsSliceFromHeaderLocked(&hdr, hint)
	if err != nil {
		return nil, err
	}
	mb, err := e.loadMailboxLocked(&hdr, hint)
	if err != nil {
		return nil, err
	}
	idem, err := e.extractIdemInfoLocked(headH, hint)
	if err != nil {
		return nil, err
	}
	return &overlayRunModel{
		live:          true,
		gen:           ent.Generation,
		meta:          rm,
		events:        evts,
		items:         items,
		itemInputs:    inputs,
		order:         order,
		pending:       pending,
		subRecords:    subs,
		deferAggBytes: hdr.DeferAggBytes,
		mailbox:       mb,
		idemInfo:      idem,
	}, nil
}

// loadBaseModelFromColdOffLock builds an overlayRunModel from a cold.ColdRunData
// read off-lock.
func loadBaseModelFromColdOffLock(gen uint32, coldRun *cold.ColdRunData) (*overlayRunModel, error) {
	cm, err := decodeColdMetaBytes(coldRun.MetaBytes)
	if err != nil {
		return nil, err
	}
	rm, err := coldMetaToRecordMeta(cm)
	if err != nil {
		return nil, err
	}
	evts, err := decodeEvents(coldRun.EventsBytes)
	if err != nil {
		return nil, err
	}
	var inputs map[string][]byte
	if len(coldRun.StepInBytes) > 0 {
		inputs, err = decodeStepInputs(coldRun.StepInBytes)
		if err != nil {
			return nil, err
		}
	}
	items := make(map[string][]byte, len(coldRun.Steps))
	for _, s := range coldRun.Steps {
		items[s.ID] = bytes.Clone(s.Data)
	}
	var order []string
	if len(coldRun.StackIDs) > 0 {
		order = append([]string(nil), coldRun.StackIDs...)
	}
	var pending []string
	if len(cm.Pending) > 0 {
		pending, err = decodePendingSet(cm.Pending)
		if err != nil {
			return nil, err
		}
	}
	var subs []record.SubRecord
	if len(coldRun.DeferBytes) > 0 {
		entries, err := decodeColdSubRecords(coldRun.DeferBytes)
		if err != nil {
			return nil, err
		}
		subs = coldSubRecordsToSlice(entries)
	}
	mb := newStoredMailboxState()
	if len(cm.Inbox) > 0 {
		mb, err = decodeMailboxState(cm.Inbox)
		if err != nil {
			return nil, err
		}
	}
	auxKeys, err := extractMetaAuxKeys(cm.MetaAux)
	if err != nil {
		return nil, err
	}
	idemExpMS := cm.IdemExpiresAtMS
	if idemExpMS <= 0 {
		idemExpMS = auxKeys.IdemExpiresAtMS
	}
	return &overlayRunModel{
		live:          true,
		gen:           gen,
		meta:          rm,
		events:        evts,
		items:         items,
		itemInputs:    inputs,
		order:         order,
		pending:       pending,
		subRecords:    subs,
		deferAggBytes: cm.DeferAggBytes,
		mailbox:       mb,
		idemInfo: runIdemInfo{
			localKeys:       auxKeys.LocalKeys,
			globalKey:       auxKeys.GlobalKey,
			prevKeys:        auxKeys.PrevKeys,
			idemExpiresAtMS: idemExpMS,
			isMigrated:      cm.HdrFlags&hdrFlagMigrated != 0,
		},
	}, nil
}

// loadBaseModelFromHotDeltaLocked captures the hot-delta portion of a
// TierColdWithHotDelta run under sp.mu so it can be merged with the cold base
// off-lock.
func (e *Engine) loadBaseModelFromHotDeltaLocked(ent *RunIndexEntry, hint uint32) (*overlayRunModel, error) {
	headH, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}
	rm, err := e.loadRecordMetaLocked(headChunk, &hdr, hint)
	if err != nil {
		return nil, err
	}
	items := make(map[string][]byte, min(int(hdr.StepCount), 1024))
	if hdr.InlineStepsLen > 0 {
		if err := loadAllInlineSteps(headChunk, &hdr, items); err != nil {
			return nil, err
		}
	} else if hdr.StepHeadHandle != InvalidHandle {
		if err := loadAllStepsFromChain(e.alloc, hdr.StepHeadHandle, items, hint); err != nil {
			return nil, err
		}
	}
	order, err := e.readStackFromHeadLocked(headChunk, &hdr, hint)
	if err != nil {
		return nil, err
	}
	pending, err := e.readPendingLocked(headChunk, &hdr, hint)
	if err != nil {
		return nil, err
	}
	subs, err := e.loadSubRecordsSliceFromHeaderLocked(&hdr, hint)
	if err != nil {
		return nil, err
	}
	mb, err := e.loadMailboxLocked(&hdr, hint)
	if err != nil {
		return nil, err
	}
	idem, err := e.extractIdemInfoLocked(headH, hint)
	if err != nil {
		return nil, err
	}
	return &overlayRunModel{
		live:          true,
		gen:           ent.Generation,
		meta:          rm,
		items:         items,
		order:         order,
		pending:       pending,
		subRecords:    subs,
		deferAggBytes: hdr.DeferAggBytes,
		mailbox:       mb,
		idemInfo:      idem,
	}, nil
}

func mergeColdBaseIntoModel(hotDelta *overlayRunModel, coldRun *cold.ColdRunData) error {
	evts, err := decodeEvents(coldRun.EventsBytes)
	if err != nil {
		return err
	}
	hotDelta.events = evts
	if len(coldRun.StepInBytes) > 0 {
		inputs, err := decodeStepInputs(coldRun.StepInBytes)
		if err != nil {
			return err
		}
		hotDelta.itemInputs = inputs
	}
	if hotDelta.items == nil {
		hotDelta.items = make(map[string][]byte, len(coldRun.Steps))
	}
	for _, s := range coldRun.Steps {
		if _, overridden := hotDelta.items[s.ID]; !overridden {
			hotDelta.items[s.ID] = bytes.Clone(s.Data)
		}
	}
	if len(coldRun.StackIDs) > 0 {
		merged := make([]string, 0, len(coldRun.StackIDs)+len(hotDelta.order))
		merged = append(merged, coldRun.StackIDs...)
		merged = append(merged, hotDelta.order...)
		hotDelta.order = merged
	}
	return nil
}

// loadCommittedModelForMutation builds the committed overlayRunModel for id
// under sp.mu.Lock(), or returns (nil, coldLoc, true, nil) when a cold base
// must be loaded off-lock and passed back on retry.
// Callers may pass a cached (cachedColdLoc, cachedColdRun) across retries.
func (e *Engine) loadCommittedModelLocked(
	sp *indexSprig,
	slot uint32,
	ent *RunIndexEntry,
	found bool,
	id ulid.ULID,
	committed uint64,
	hint uint32,
	cachedColdLoc cold.ColdLoc,
	cachedColdRun *cold.ColdRunData,
) (model *overlayRunModel, needColdLoc cold.ColdLoc, err error) {
	var recBuf [16]*runOverlayRec
	recs, lastStruct := e.collectCommittedOverlayLocked(sp, id, committed, recBuf[:0])

	if lastStruct >= 0 {
		m := &overlayRunModel{}
		if found {
			m.gen = ent.Generation
			if ent.TierState() == TierTombstone {
				m.tombstoned = true
				m.tombTouchSec = sp.tombLastTouchSecLocked(slot)
			}
		}
		if recs[lastStruct].subOp == runWALOpMigrateRun {
			dec := recs[lastStruct].decoded.payload.(*decodedWALMigrateRun)
			if dec.Req.Meta.QueueRoutingKey == ([16]byte{}) {
				priorRoute, needBase := resolveOverlayPriorQueueRoute(recs[:lastStruct])
				if priorRoute != ([16]byte{}) {
					m.meta.QueueRoutingKey = priorRoute
				} else if needBase && found && ent.IsLive() {
					// Preserve QueueRoutingKey from existing base if Migrate leaves it zero.
					if ent.TierState() == TierCold {
						loc := e.slotColdLocLocked(ent, hint)
						if cachedColdLoc != loc || cachedColdRun == nil {
							return nil, loc, nil
						}
						if cm, cErr := decodeColdMetaBytes(cachedColdRun.MetaBytes); cErr == nil {
							m.meta.QueueRoutingKey = cm.QueueRoutingKey
						}
					} else if headChunk := e.slotHeadChunkLocked(ent, hint); headChunk != nil {
						m.meta.QueueRoutingKey = hotHeadQueueRoutingKey(headChunk)
					}
				}
			}
		}
		for i := lastStruct; i < len(recs); i++ {
			m.applyRec(recs[i])
		}
		return m, 0, nil
	}

	// No structural op in committed overlay; base comes from RunIndex.
	if !found {
		return &overlayRunModel{}, 0, nil
	}
	if !ent.IsLive() {
		return &overlayRunModel{
			live:         false,
			tombstoned:   ent.TierState() == TierTombstone,
			tombTouchSec: sp.tombLastTouchSecLocked(slot),
			gen:          ent.Generation,
		}, 0, nil
	}

	tier := ent.TierState()
	coldLoc := e.slotColdLocLocked(ent, hint)
	var m *overlayRunModel
	if tier == TierHot || (tier == TierFlushing && coldLoc.IsZero()) {
		m, err = e.loadBaseModelFromHotLocked(ent, hint)
		if err != nil {
			return nil, 0, err
		}
	} else if tier == TierCold {
		if cachedColdLoc != coldLoc || cachedColdRun == nil {
			return nil, coldLoc, nil
		}
		m, err = loadBaseModelFromColdOffLock(ent.Generation, cachedColdRun)
		if err != nil {
			return nil, 0, err
		}
	} else {
		if cachedColdLoc != coldLoc || cachedColdRun == nil {
			return nil, coldLoc, nil
		}
		m, err = e.loadBaseModelFromHotDeltaLocked(ent, hint)
		if err != nil {
			return nil, 0, err
		}
		if err = mergeColdBaseIntoModel(m, cachedColdRun); err != nil {
			return nil, 0, err
		}
	}

	for _, r := range recs {
		m.applyRec(r)
	}
	return m, 0, nil
}

package engine

import (
	"math/bits"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

const (
	// DefaultQueueArenaMaxBytes caps per-node/per-group off-heap user-data arena
	// memory (1 GiB).
	DefaultQueueArenaMaxBytes int64 = 1 << 30

	// DefaultArenaIdleSlabHysteresis is the default number of empty slabs kept
	// per size class to avoid heap allocation churn on hot alloc/free cycles.
	DefaultArenaIdleSlabHysteresis = 2

	numSlabClasses   = 12
	minSlabSlotBytes = 64
	maxSlabSlotBytes = 32 << 10 // 32 KiB; larger payloads use direct jumbo slices

	handleKindJumboBit uint64 = 1 << 63
	slabSlotMask       uint64 = 0x3F
	slabIdxShift              = 6
	slabIdxMask        uint64 = 0x0FFFFFFF
	slabClassShift            = 34
	slabClassMask      uint64 = 0x1F
	slabGenShift              = 39
	slabGenMask        uint64 = 0x00FFFFFF

	jumboIdxMask  uint64 = 0xFFFFFFFF
	jumboGenShift        = 32
	jumboGenMask  uint64 = 0x7FFFFFFF

	maxCachedL1Counters = 4096
)

type slabClassSpec struct {
	slotBytes    int64
	slotsPerSlab uint16
	slabBytes    int64
}

var slabClasses = [numSlabClasses]slabClassSpec{
	{slotBytes: 64, slotsPerSlab: 64, slabBytes: 4 << 10},
	{slotBytes: 128, slotsPerSlab: 64, slabBytes: 8 << 10},
	{slotBytes: 256, slotsPerSlab: 64, slabBytes: 16 << 10},
	{slotBytes: 512, slotsPerSlab: 64, slabBytes: 32 << 10},
	{slotBytes: 1 << 10, slotsPerSlab: 64, slabBytes: 64 << 10},
	{slotBytes: 1280, slotsPerSlab: 48, slabBytes: 60 << 10},
	{slotBytes: 1792, slotsPerSlab: 32, slabBytes: 56 << 10},
	{slotBytes: 2 << 10, slotsPerSlab: 32, slabBytes: 64 << 10},
	{slotBytes: 4 << 10, slotsPerSlab: 16, slabBytes: 64 << 10},
	{slotBytes: 8 << 10, slotsPerSlab: 8, slabBytes: 64 << 10},
	{slotBytes: 16 << 10, slotsPerSlab: 4, slabBytes: 64 << 10},
	{slotBytes: 32 << 10, slotsPerSlab: 2, slabBytes: 64 << 10},
}

// ArenaHandle is a compact, pointer-free 64-bit handle referencing an item
// stored in an Arena. It encodes storage kind (slab vs jumbo), index, and a
// monotonic generation tag so stale and double-free accesses are detected.
type ArenaHandle uint64

// ArenaConfig configures a chunked byte-slab Arena.
type ArenaConfig struct {
	// Budget optionally attaches the Arena to a node-wide ElasticArenaBudget
	// before any allocation. When nil, the Arena operates standalone.
	Budget *ElasticArenaBudget
	// MaxBytes optionally caps total allocated item bytes for this Arena
	// (0 = unbounded / governed by Budget).
	MaxBytes int64
	// Evictor is an optional callback invoked by ElasticArenaBudget strictly
	// off-lock to spill hot items when another arena requires floor or fair
	// share credits.
	Evictor ArenaEvictor
	// IdleSlabHysteresis sets how many empty slabs per size class are retained
	// to avoid heap allocation churn on hot alloc/free cycles. When 0, defaults
	// to DefaultArenaIdleSlabHysteresis (2). Set < 0 to drop empty slabs
	// immediately on Free.
	IdleSlabHysteresis int
}

// ArenaStats snapshots live item, backing slab, credit, and rejection counters
// for an Arena.
type ArenaStats struct {
	LiveItems          int64
	LiveBytes          int64
	AllocatedBytes     int64
	AllocatedChunks    int64
	GrantedBytes       int64
	HeadroomBytes      int64
	RejectsGeneral     uint64
	RejectsTenantCap   uint64
	ZeroColdAllocBytes int64
}

type slotMeta struct {
	l1           [16]byte
	length       uint32
	gen          uint32
	fromHeadroom bool
	bypassedCap  bool
}

type arenaSlab struct {
	data      []byte
	meta      []slotMeta
	freeMask  uint64
	liveCount uint16
	gen       uint32
	listPos   int32
	inPartial bool
	inIdle    bool
}

type slabClassState struct {
	slabs   []arenaSlab
	partial []uint32
	idle    []uint32
	dropped []uint32
}

type jumboSlot struct {
	data         []byte
	l1           [16]byte
	gen          uint32
	fromHeadroom bool
	occupied     bool
	bypassedCap  bool
}

type evictorHolder struct {
	ev ArenaEvictor
}

// Arena stores hot item payloads in fixed-size pointer-free byte slabs (with
// direct slices for jumbo items up to queue.MaxItemPayloadBytes) guarded by
// lockrank.QueueArena (rank 35).
type Arena struct {
	maxBytes           int64
	idleSlabHysteresis int

	// Atomic budget coordination fields read off Arena.mu by ElasticArenaBudget.
	grantedBytes      atomic.Int64
	headroomUsedBytes atomic.Int64
	bypassUsedBytes   atomic.Int64
	needsFloor        atomic.Bool
	needsFair         atomic.Bool
	budgetActive      atomic.Bool
	closed            atomic.Bool
	budgetPtr         atomic.Pointer[ElasticArenaBudget]
	evictorPtr        atomic.Pointer[evictorHolder]

	rejectsGeneral   atomic.Uint64
	rejectsTenantCap atomic.Uint64

	mu                lockrank.Mutex[lockrank.QueueArena]
	budget            *ElasticArenaBudget
	usedGeneralBytes  int64
	usedHeadroomBytes int64
	usedBypassBytes   int64
	liveItems         int64
	liveBytes         int64
	allocatedBytes    int64
	allocatedChunks   int64

	// Per-arena L1 accounting and cached budget counter pointers to keep the
	// hot Alloc/Free path free of sync.Map interface boxing allocations.
	l1Bytes    map[[16]byte]int64
	l1Counters map[[16]byte]*atomic.Int64

	classes   [numSlabClasses]slabClassState
	jumbos    []jumboSlot
	freeJumbo []uint32

	// Snapshot pinning defers slab/jumbo reuse while Checkpoint copies payload
	// bytes off commitMu so handles snapshotted under commitMu remain immutable.
	snapPins        int
	deferredFrees   []ArenaHandle
	deferredFreeSet map[ArenaHandle]struct{}
}

// NewArena constructs an Arena and attaches it to cfg.Budget (if non-nil)
// before returning.
func NewArena(cfg ArenaConfig) *Arena {
	hyst := cfg.IdleSlabHysteresis
	switch {
	case hyst < 0:
		hyst = 0
	case hyst == 0:
		hyst = DefaultArenaIdleSlabHysteresis
	}
	a := &Arena{
		maxBytes:           max(int64(0), cfg.MaxBytes),
		idleSlabHysteresis: hyst,
		l1Bytes:            make(map[[16]byte]int64),
		l1Counters:         make(map[[16]byte]*atomic.Int64),
	}
	if cfg.Evictor != nil {
		a.evictorPtr.Store(&evictorHolder{ev: cfg.Evictor})
	}
	if cfg.Budget != nil {
		cfg.Budget.Register(a)
	}
	return a
}

// SetEvictor installs or replaces the optional ArenaEvictor callback used by
// ElasticArenaBudget during off-lock reclamation.
func (a *Arena) SetEvictor(ev ArenaEvictor) {
	if a == nil {
		return
	}
	if ev == nil {
		a.evictorPtr.Store(nil)
		return
	}
	a.evictorPtr.Store(&evictorHolder{ev: ev})
}

func (a *Arena) evictor() ArenaEvictor {
	if h := a.evictorPtr.Load(); h != nil {
		return h.ev
	}
	return nil
}

// IsClosed reports whether Close has been called on a.
func (a *Arena) IsClosed() bool {
	return a == nil || a.closed.Load()
}

func sizeClassFor(n int) (int, bool) {
	if n <= minSlabSlotBytes {
		return 0, true
	}
	if n > maxSlabSlotBytes {
		return -1, false
	}
	if n <= 1024 {
		return bits.Len(uint(n-1)) - 6, true
	}
	if n <= 1280 {
		return 5, true
	}
	if n <= 1792 {
		return 6, true
	}
	if n <= 2048 {
		return 7, true
	}
	return bits.Len(uint(n-1)) - 4, true
}

func fullSlotMask(n uint16) uint64 {
	if n >= 64 {
		return ^uint64(0)
	}
	return (uint64(1) << n) - 1
}

func nextSlabGen(prev uint32) uint32 {
	g := (prev + 1) & uint32(slabGenMask)
	if g == 0 {
		g = 1
	}
	return g
}

func nextJumboGen(prev uint32) uint32 {
	g := (prev + 1) & uint32(jumboGenMask)
	if g == 0 {
		g = 1
	}
	return g
}

func encodeSlabHandle(classIdx int, slabIdx, slotIdx, gen uint32) ArenaHandle {
	return ArenaHandle(
		(uint64(gen)&slabGenMask)<<slabGenShift |
			(uint64(classIdx)&slabClassMask)<<slabClassShift |
			(uint64(slabIdx)&slabIdxMask)<<slabIdxShift |
			(uint64(slotIdx) & slabSlotMask),
	)
}

func encodeJumboHandle(jumboIdx, gen uint32) ArenaHandle {
	return ArenaHandle(
		handleKindJumboBit |
			(uint64(gen)&jumboGenMask)<<jumboGenShift |
			(uint64(jumboIdx) & jumboIdxMask),
	)
}

// Alloc copies data into a slab slot (or direct jumbo slice for payloads above
// 32 KiB) and charges exact allocated bytes to the attached ElasticArenaBudget.
// Returns queue.ErrArenaFull with zero leaked credits if the tenant hard cap or
// pool capacity is exhausted.
func (a *Arena) Alloc(l1 [16]byte, data []byte) (ArenaHandle, error) {
	return a.allocInternal(l1, data, false)
}

// AllocBypassCap allocates data into a slab slot (or direct jumbo slice) while
// bypassing ArenaConfig.MaxBytes, TenantHardCapBytes, and ElasticArenaBudget
// capacity limits. Used when restoring hot items of a read-only frozen
// partition that cannot spill to its frozen coldstore. Bypassed handles are
// tracked separately from budget credits so Free and Close never underflow
// budget or L1 counters while still counting toward MaxBytes for subsequent
// normal Alloc calls.
func (a *Arena) AllocBypassCap(l1 [16]byte, data []byte) (ArenaHandle, error) {
	return a.allocInternal(l1, data, true)
}

func (a *Arena) allocInternal(l1 [16]byte, data []byte, bypassCap bool) (ArenaHandle, error) {
	if len(data) > queue.MaxItemPayloadBytes {
		return 0, queue.ErrInvalidArg
	}
	classIdx, isSlab := sizeClassFor(len(data))
	var chargeBytes int64
	if isSlab {
		chargeBytes = slabClasses[classIdx].slotBytes
	} else {
		chargeBytes = int64(len(data))
	}

	var (
		b            *ElasticArenaBudget
		triggerSpill bool
	)

	a.mu.Lock()
	if a.closed.Load() {
		a.mu.Unlock()
		return 0, queue.ErrClosed
	}

	b = a.budget
	fromHeadroom := false
	if bypassCap {
		a.usedBypassBytes += chargeBytes
		a.bypassUsedBytes.Add(chargeBytes)
		if b != nil && b.generalPoolBytes > 0 {
			a.clearNeedsFloorLocked()
			a.clearNeedsFairLocked()
		}
	} else {
		totalUsed := a.usedGeneralBytes + a.usedHeadroomBytes + a.usedBypassBytes
		if a.maxBytes > 0 && totalUsed+chargeBytes > a.maxBytes {
			a.mu.Unlock()
			a.rejectsGeneral.Add(1)
			return 0, queue.ErrArenaFull
		}

		// Step 1: reserve per-L1 tenant accounting and enforce TenantHardCapBytes.
		var (
			l1Counter  *atomic.Int64
			newL1Bytes int64
		)
		if b != nil && b.tracksL1() {
			var ok bool
			l1Counter, newL1Bytes, ok = b.tryReserveL1WithCache(l1, a.l1Counters[l1], chargeBytes)
			if !ok {
				a.mu.Unlock()
				a.rejectsTenantCap.Add(1)
				return 0, queue.ErrArenaFull
			}
		}

		// Step 2: reserve byte credits from general pool first, then quiet-tenant
		// reserved headroom if eligible.
		if b != nil && b.totalBytes > 0 {
			curGranted := a.grantedBytes.Load()
			slack := curGranted - a.usedGeneralBytes
			if slack < chargeBytes && b.generalPoolBytes > 0 {
				shortfall := chargeBytes - slack
				var maxBorrow int64
				if a.maxBytes > 0 {
					maxBorrow = max(int64(0), a.generalCapLocked()-curGranted)
				}
				if borrowed := b.tryBorrowGeneral(curGranted, shortfall, maxBorrow); borrowed > 0 {
					curGranted = a.grantedBytes.Add(borrowed)
					slack = curGranted - a.usedGeneralBytes
					a.syncBudgetActiveLocked()
				}
			}

			if slack >= chargeBytes {
				a.usedGeneralBytes += chargeBytes
				b.liveGeneralBytes.Add(chargeBytes)
				floor := b.EffectiveFloorBytes()
				fair := b.FairShareBytes()
				if a.maxBytes > 0 {
					capLimit := a.generalCapLocked()
					floor = min(floor, capLimit)
					fair = min(fair, capLimit)
				}
				if curGranted >= floor {
					a.clearNeedsFloorLocked()
				}
				if curGranted >= fair {
					a.clearNeedsFairLocked()
				}
			} else if b.reservedHeadroomBytes > 0 && b.tenantSoftCapBytes > 0 && newL1Bytes <= b.tenantSoftCapBytes && b.tryTakeHeadroom(chargeBytes) {
				fromHeadroom = true
				a.usedHeadroomBytes += chargeBytes
				a.headroomUsedBytes.Add(chargeBytes)
				b.liveHeadroomBytes.Add(chargeBytes)
				if a.maxBytes > 0 {
					capLimit := a.generalCapLocked()
					if curGranted >= min(b.EffectiveFloorBytes(), capLimit) {
						a.clearNeedsFloorLocked()
					}
					if curGranted >= min(b.FairShareBytes(), capLimit) {
						a.clearNeedsFairLocked()
					}
				}
			} else {
				if b.generalPoolBytes > 0 {
					floor := b.EffectiveFloorBytes()
					fair := b.FairShareBytes()
					if a.maxBytes > 0 {
						capLimit := a.generalCapLocked()
						floor = min(floor, capLimit)
						fair = min(fair, capLimit)
					}
					if curGranted < floor {
						a.markNeedsFloorLocked(b)
						b.signalReclaim()
					} else if curGranted < fair {
						a.markNeedsFairLocked(b)
						b.signalReclaim()
					}
				}
				if b.tracksL1() {
					b.releaseL1Counter(l1, l1Counter, chargeBytes)
				}
				a.mu.Unlock()
				a.rejectsGeneral.Add(1)
				return 0, queue.ErrArenaFull
			}
		} else {
			a.usedGeneralBytes += chargeBytes
		}

		if b != nil && b.tracksL1() {
			a.l1Bytes[l1] += chargeBytes
			if l1Counter != nil {
				a.l1Counters[l1] = l1Counter
			}
		}
	}

	// Step 3: allocate storage slot and copy payload bytes.
	var h ArenaHandle
	if isSlab {
		h = a.allocSlabLocked(classIdx, l1, data, fromHeadroom, bypassCap)
	} else {
		h = a.allocJumboLocked(l1, data, fromHeadroom, bypassCap)
	}
	a.liveItems++
	a.liveBytes += int64(len(data))

	if !bypassCap && b != nil {
		triggerSpill = b.checkSpillTrigger()
	}
	a.mu.Unlock()

	if triggerSpill {
		b.notifySpillSignal()
	}
	return h, nil
}

func (a *Arena) allocSlabLocked(classIdx int, l1 [16]byte, data []byte, fromHeadroom, bypassedCap bool) ArenaHandle {
	spec := slabClasses[classIdx]
	cs := &a.classes[classIdx]

	var slabIdx uint32
	if n := len(cs.partial); n > 0 {
		slabIdx = cs.partial[n-1]
	} else if n := len(cs.idle); n > 0 {
		slabIdx = cs.idle[n-1]
		cs.idle = cs.idle[:n-1]
		s := &cs.slabs[slabIdx]
		s.inIdle = false
		s.listPos = -1
	} else {
		if n := len(cs.dropped); n > 0 {
			slabIdx = cs.dropped[n-1]
			cs.dropped = cs.dropped[:n-1]
		} else {
			slabIdx = uint32(len(cs.slabs))
			cs.slabs = append(cs.slabs, arenaSlab{listPos: -1})
		}
		s := &cs.slabs[slabIdx]
		s.data = make([]byte, spec.slabBytes)
		s.meta = make([]slotMeta, spec.slotsPerSlab)
		s.freeMask = fullSlotMask(spec.slotsPerSlab)
		s.liveCount = 0
		s.listPos = -1
		s.inPartial = false
		s.inIdle = false
		a.allocatedBytes += spec.slabBytes
		a.allocatedChunks++
	}

	s := &cs.slabs[slabIdx]
	assertInvariant(s.freeMask != 0, "partial/new slab has zero free slots")
	slotIdx := uint32(bits.TrailingZeros64(s.freeMask))
	s.freeMask &^= uint64(1) << slotIdx
	s.liveCount++
	s.gen = nextSlabGen(s.gen)
	gen := s.gen

	off := int64(slotIdx) * spec.slotBytes
	copy(s.data[off:off+int64(len(data))], data)
	s.meta[slotIdx] = slotMeta{
		l1:           l1,
		length:       uint32(len(data)),
		gen:          gen,
		fromHeadroom: fromHeadroom,
		bypassedCap:  bypassedCap,
	}

	if s.liveCount == spec.slotsPerSlab {
		if s.inPartial {
			cs.removePartialLocked(slabIdx)
		}
	} else if !s.inPartial {
		cs.pushPartialLocked(slabIdx)
	}

	assertInvariant(bits.OnesCount64(s.freeMask)+int(s.liveCount) == int(spec.slotsPerSlab), "slab freeMask/liveCount mismatch")
	return encodeSlabHandle(classIdx, slabIdx, slotIdx, gen)
}

func (a *Arena) allocJumboLocked(l1 [16]byte, data []byte, fromHeadroom, bypassedCap bool) ArenaHandle {
	var idx uint32
	if n := len(a.freeJumbo); n > 0 {
		idx = a.freeJumbo[n-1]
		a.freeJumbo = a.freeJumbo[:n-1]
	} else {
		idx = uint32(len(a.jumbos))
		a.jumbos = append(a.jumbos, jumboSlot{})
	}
	js := &a.jumbos[idx]
	buf := make([]byte, len(data))
	copy(buf, data)
	js.data = buf
	js.l1 = l1
	js.gen = nextJumboGen(js.gen)
	js.fromHeadroom = fromHeadroom
	js.bypassedCap = bypassedCap
	js.occupied = true
	a.allocatedBytes += int64(len(buf))
	a.allocatedChunks++
	return encodeJumboHandle(idx, js.gen)
}

func (cs *slabClassState) pushPartialLocked(slabIdx uint32) {
	s := &cs.slabs[slabIdx]
	assertInvariant(!s.inPartial && !s.inIdle, "slab already on a list")
	s.listPos = int32(len(cs.partial))
	s.inPartial = true
	cs.partial = append(cs.partial, slabIdx)
}

func (cs *slabClassState) removePartialLocked(slabIdx uint32) {
	s := &cs.slabs[slabIdx]
	assertInvariant(s.inPartial, "slab not in partial list")
	pos := int(s.listPos)
	last := len(cs.partial) - 1
	if pos != last {
		moved := cs.partial[last]
		cs.partial[pos] = moved
		cs.slabs[moved].listPos = int32(pos)
	}
	cs.partial = cs.partial[:last]
	s.inPartial = false
	s.listPos = -1
}

func (cs *slabClassState) pushIdleLocked(slabIdx uint32) {
	s := &cs.slabs[slabIdx]
	assertInvariant(!s.inPartial && !s.inIdle, "slab already on a list")
	s.listPos = int32(len(cs.idle))
	s.inIdle = true
	cs.idle = append(cs.idle, slabIdx)
}

func (a *Arena) lookupLocked(h ArenaHandle) ([]byte, bool) {
	if a.snapPins > 0 && a.deferredFreeSet != nil {
		if _, freed := a.deferredFreeSet[h]; freed {
			return nil, false
		}
	}
	return a.lookupRawLocked(h)
}

func (a *Arena) lookupRawLocked(h ArenaHandle) ([]byte, bool) {
	if h == 0 || a.closed.Load() {
		return nil, false
	}
	if (uint64(h) & handleKindJumboBit) != 0 {
		idx := uint32(uint64(h) & jumboIdxMask)
		gen := uint32((uint64(h) >> jumboGenShift) & jumboGenMask)
		if gen == 0 || uint64(idx) >= uint64(len(a.jumbos)) {
			return nil, false
		}
		js := &a.jumbos[idx]
		if !js.occupied || js.gen != gen {
			return nil, false
		}
		return js.data, true
	}

	slotIdx := uint32(uint64(h) & slabSlotMask)
	slabIdx := uint32((uint64(h) >> slabIdxShift) & slabIdxMask)
	classIdx := int((uint64(h) >> slabClassShift) & slabClassMask)
	gen := uint32((uint64(h) >> slabGenShift) & slabGenMask)
	if gen == 0 || classIdx >= numSlabClasses {
		return nil, false
	}
	spec := slabClasses[classIdx]
	if uint16(slotIdx) >= spec.slotsPerSlab {
		return nil, false
	}
	cs := &a.classes[classIdx]
	if uint64(slabIdx) >= uint64(len(cs.slabs)) {
		return nil, false
	}
	s := &cs.slabs[slabIdx]
	if s.data == nil || (s.freeMask&(uint64(1)<<slotIdx)) != 0 {
		return nil, false
	}
	meta := &s.meta[slotIdx]
	if meta.gen != gen {
		return nil, false
	}
	off := int64(slotIdx) * spec.slotBytes
	return s.data[off : off+int64(meta.length)], true
}

// ReadInto copies the payload referenced by h into dst (reusing dst if cap(dst)
// is large enough, otherwise allocating a new slice). Callers never hold a
// borrowed pointer into slab memory after ReadInto returns.
func (a *Arena) ReadInto(h ArenaHandle, dst []byte) ([]byte, bool) {
	a.mu.Lock()
	src, ok := a.lookupLocked(h)
	if !ok {
		a.mu.Unlock()
		return nil, false
	}
	var out []byte
	if cap(dst) >= len(src) {
		out = dst[:len(src)]
	} else {
		out = make([]byte, len(src))
	}
	copy(out, src)
	a.mu.Unlock()
	return out, true
}

// BytesCopy returns a freshly allocated copy of the payload referenced by h.
func (a *Arena) BytesCopy(h ArenaHandle) ([]byte, bool) {
	return a.ReadInto(h, nil)
}

// AppendBytesBatch appends the payload bytes for each handle in handles into
// dst under a single Arena.mu hold, appending each payload's byte length (or -1
// if invalid/freed) to lens.
func (a *Arena) AppendBytesBatch(handles []ArenaHandle, dst []byte, lens []int) ([]byte, []int) {
	if len(handles) == 0 {
		return dst, lens
	}
	a.mu.Lock()
	for _, h := range handles {
		src, ok := a.lookupLocked(h)
		if !ok {
			lens = append(lens, -1)
			continue
		}
		dst = append(dst, src...)
		lens = append(lens, len(src))
	}
	a.mu.Unlock()
	return dst, lens
}

// Len returns the payload byte length referenced by h, or 0 if h is invalid or
// freed.
func (a *Arena) Len(h ArenaHandle) int {
	a.mu.Lock()
	src, ok := a.lookupLocked(h)
	n := len(src)
	a.mu.Unlock()
	if !ok {
		return 0
	}
	return n
}

// BeginSnapshotPin pins all currently live handles against physical reuse until
// the matching EndSnapshotPin call so Checkpoint can copy Arena bytes off commitMu.
func (a *Arena) BeginSnapshotPin() {
	a.mu.Lock()
	a.snapPins++
	a.mu.Unlock()
}

// EndSnapshotPin releases a snapshot pin and physically frees any handles whose
// Free calls were deferred while pinned.
func (a *Arena) EndSnapshotPin() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.snapPins <= 0 {
		return
	}
	a.snapPins--
	if a.snapPins > 0 || len(a.deferredFrees) == 0 {
		return
	}
	pending := a.deferredFrees
	a.deferredFrees = nil
	a.deferredFreeSet = nil
	if a.closed.Load() {
		return
	}
	for _, h := range pending {
		a.freeLocked(h)
	}
}

// AppendSnapshotBytesBatch appends the payload bytes for each handle in handles
// into dst while a snapshot pin is active, reading even handles whose Free was
// deferred after the snapshot was taken.
func (a *Arena) AppendSnapshotBytesBatch(handles []ArenaHandle, dst []byte, lens []int) ([]byte, []int) {
	if len(handles) == 0 {
		return dst, lens
	}
	a.mu.Lock()
	for _, h := range handles {
		src, ok := a.lookupRawLocked(h)
		if !ok {
			lens = append(lens, -1)
			continue
		}
		dst = append(dst, src...)
		lens = append(lens, len(src))
	}
	a.mu.Unlock()
	return dst, lens
}

// Free releases the slot referenced by h, poisons freed bytes under
// -tags=invariants, drops empty slabs beyond idle hysteresis, and returns
// credits to the attached ElasticArenaBudget.
//
// In standard builds, freeing a stale or already-freed handle returns false.
// Under -tags=invariants, freeing a non-zero stale or already-freed handle
// panics to surface double-free bugs immediately.
func (a *Arena) Free(h ArenaHandle) bool {
	if h == 0 {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed.Load() {
		return false
	}
	if a.snapPins > 0 {
		if a.deferredFreeSet != nil {
			if _, dup := a.deferredFreeSet[h]; dup {
				assertInvariant(false, "arena: double-free while snapshot pinned")
				return false
			}
		}
		if _, ok := a.lookupRawLocked(h); !ok {
			assertInvariant(false, "arena: double-free or stale handle while snapshot pinned")
			return false
		}
		if a.deferredFreeSet == nil {
			a.deferredFreeSet = make(map[ArenaHandle]struct{})
		}
		a.deferredFreeSet[h] = struct{}{}
		a.deferredFrees = append(a.deferredFrees, h)
		return true
	}
	return a.freeLocked(h)
}

func (a *Arena) freeLocked(h ArenaHandle) bool {
	var (
		l1           [16]byte
		chargeBytes  int64
		payloadLen   int64
		fromHeadroom bool
		bypassedCap  bool
	)

	if (uint64(h) & handleKindJumboBit) != 0 {
		idx := uint32(uint64(h) & jumboIdxMask)
		gen := uint32((uint64(h) >> jumboGenShift) & jumboGenMask)
		if gen == 0 || uint64(idx) >= uint64(len(a.jumbos)) {
			assertInvariant(false, "arena: double-free or invalid jumbo handle")
			return false
		}
		js := &a.jumbos[idx]
		if !js.occupied || js.gen != gen {
			assertInvariant(false, "arena: double-free or stale jumbo handle")
			return false
		}
		l1 = js.l1
		payloadLen = int64(len(js.data))
		chargeBytes = payloadLen
		fromHeadroom = js.fromHeadroom
		bypassedCap = js.bypassedCap
		poisonFreeBytes(js.data)
		js.data = nil
		js.l1 = [16]byte{}
		js.fromHeadroom = false
		js.bypassedCap = false
		js.occupied = false
		js.gen = nextJumboGen(js.gen)
		a.freeJumbo = append(a.freeJumbo, idx)
		a.allocatedBytes -= chargeBytes
		a.allocatedChunks--
	} else {
		slotIdx := uint32(uint64(h) & slabSlotMask)
		slabIdx := uint32((uint64(h) >> slabIdxShift) & slabIdxMask)
		classIdx := int((uint64(h) >> slabClassShift) & slabClassMask)
		gen := uint32((uint64(h) >> slabGenShift) & slabGenMask)
		if gen == 0 || classIdx >= numSlabClasses {
			assertInvariant(false, "arena: invalid slab handle")
			return false
		}
		spec := slabClasses[classIdx]
		if uint16(slotIdx) >= spec.slotsPerSlab {
			assertInvariant(false, "arena: out-of-range slab slot handle")
			return false
		}
		cs := &a.classes[classIdx]
		if uint64(slabIdx) >= uint64(len(cs.slabs)) {
			assertInvariant(false, "arena: out-of-range slab index handle")
			return false
		}
		s := &cs.slabs[slabIdx]
		bit := uint64(1) << slotIdx
		if s.data == nil || (s.freeMask&bit) != 0 {
			assertInvariant(false, "arena: double-free or stale slab handle")
			return false
		}
		meta := &s.meta[slotIdx]
		if meta.gen != gen {
			assertInvariant(false, "arena: stale generation on slab handle")
			return false
		}

		l1 = meta.l1
		payloadLen = int64(meta.length)
		chargeBytes = spec.slotBytes
		fromHeadroom = meta.fromHeadroom
		bypassedCap = meta.bypassedCap

		off := int64(slotIdx) * spec.slotBytes
		poisonFreeBytes(s.data[off : off+spec.slotBytes])
		*meta = slotMeta{}

		wasFull := s.liveCount == spec.slotsPerSlab
		s.freeMask |= bit
		s.liveCount--
		assertInvariant(bits.OnesCount64(s.freeMask)+int(s.liveCount) == int(spec.slotsPerSlab), "slab freeMask/liveCount mismatch on free")

		if s.liveCount == 0 {
			if s.inPartial {
				cs.removePartialLocked(slabIdx)
			}
			if len(cs.idle) < a.idleSlabHysteresis {
				cs.pushIdleLocked(slabIdx)
			} else {
				s.data = nil
				s.meta = nil
				s.freeMask = 0
				s.listPos = -1
				s.inPartial = false
				s.inIdle = false
				cs.dropped = append(cs.dropped, slabIdx)
				a.allocatedBytes -= spec.slabBytes
				a.allocatedChunks--
			}
		} else if wasFull {
			cs.pushPartialLocked(slabIdx)
		}
	}

	a.liveItems--
	a.liveBytes -= payloadLen
	assertInvariant(a.liveItems >= 0 && a.liveBytes >= 0, "arena live item/byte underflow")

	if bypassedCap {
		a.usedBypassBytes -= chargeBytes
		assertInvariant(a.usedBypassBytes >= 0, "arena usedBypassBytes underflow")
		a.bypassUsedBytes.Add(-chargeBytes)
		if b := a.budget; b != nil && b.totalBytes > 0 && a.liveItems == 0 {
			a.clearNeedsFloorLocked()
			a.clearNeedsFairLocked()
			a.maybeReturnGeneralCreditsLocked(b)
		}
		return true
	}

	b := a.budget
	if b != nil {
		if b.tracksL1() {
			rem := a.l1Bytes[l1] - chargeBytes
			assertInvariant(rem >= 0, "arena local L1 bytes underflow")
			c := a.l1Counters[l1]
			if rem == 0 {
				delete(a.l1Bytes, l1)
				if len(a.l1Counters) > maxCachedL1Counters {
					delete(a.l1Counters, l1)
				}
			} else {
				a.l1Bytes[l1] = rem
			}
			b.releaseL1Counter(l1, c, chargeBytes)
		}

		if b.totalBytes > 0 {
			if a.liveItems == 0 {
				a.clearNeedsFloorLocked()
				a.clearNeedsFairLocked()
			}
			if fromHeadroom {
				a.usedHeadroomBytes -= chargeBytes
				assertInvariant(a.usedHeadroomBytes >= 0, "arena usedHeadroomBytes underflow")
				a.headroomUsedBytes.Add(-chargeBytes)
				b.liveHeadroomBytes.Add(-chargeBytes)
				b.returnHeadroom(chargeBytes)
				if a.liveItems == 0 {
					a.maybeReturnGeneralCreditsLocked(b)
				}
			} else {
				a.usedGeneralBytes -= chargeBytes
				assertInvariant(a.usedGeneralBytes >= 0, "arena usedGeneralBytes underflow")
				b.liveGeneralBytes.Add(-chargeBytes)
				a.maybeReturnGeneralCreditsLocked(b)
			}
			b.maybeResetSpillLatch()
		} else {
			a.usedGeneralBytes -= chargeBytes
			assertInvariant(a.usedGeneralBytes >= 0, "arena usedGeneralBytes underflow")
		}
	} else {
		a.usedGeneralBytes -= chargeBytes
		assertInvariant(a.usedGeneralBytes >= 0, "arena usedGeneralBytes underflow")
	}

	return true
}

func (a *Arena) maybeReturnGeneralCreditsLocked(b *ElasticArenaBudget) {
	if b == nil || b.generalPoolBytes <= 0 {
		return
	}
	if a.liveItems == 0 {
		a.clearNeedsFloorLocked()
		a.clearNeedsFairLocked()
	}
	granted := a.grantedBytes.Load()
	slack := granted - a.usedGeneralBytes
	if slack <= 0 {
		return
	}
	var ret int64
	switch {
	case a.liveItems == 0:
		// Empty arena holds zero general credits so idle shards never hoard.
		ret = slack
	case b.hasPendingDemand():
		// Never surrender credits below a live arena's applicable floor/fair target.
		var keepFloor int64
		if b.floorNeedCount.Load() > 0 || b.reclaimActive.Load() > 0 {
			keepFloor = b.effectiveFloorBytes.Load()
		} else if b.fairNeedCount.Load() > 0 {
			keepFloor = b.FairShareBytes()
		}
		if a.maxBytes > 0 {
			keepFloor = min(keepFloor, a.generalCapLocked())
		}
		excess := granted - keepFloor
		if excess <= 0 {
			return
		}
		ret = min(slack, excess)
	case b.chunkBytes > 0 && slack-b.chunkBytes >= b.chunkBytes:
		ret = slack - b.chunkBytes
	default:
		return
	}
	if ret > 0 {
		a.grantedBytes.Add(-ret)
		b.returnGeneral(ret)
		a.syncBudgetActiveLocked()
	}
}

// ReclaimIdleSlabs drops all empty slabs (including idle hysteresis slabs) and
// returns any unused general-pool credit slack to ElasticArenaBudget. Returns
// the number of backing slab bytes freed.
func (a *Arena) ReclaimIdleSlabs() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed.Load() {
		return 0
	}
	var freedBytes int64
	for classIdx := range a.classes {
		cs := &a.classes[classIdx]
		spec := slabClasses[classIdx]
		for _, slabIdx := range cs.idle {
			s := &cs.slabs[slabIdx]
			assertInvariant(s.liveCount == 0 && s.data != nil, "non-empty or nil slab on idle list")
			s.data = nil
			s.meta = nil
			s.freeMask = 0
			s.listPos = -1
			s.inIdle = false
			s.inPartial = false
			cs.dropped = append(cs.dropped, slabIdx)
			a.allocatedBytes -= spec.slabBytes
			a.allocatedChunks--
			freedBytes += spec.slabBytes
		}
		cs.idle = cs.idle[:0]
	}

	if b := a.budget; b != nil && b.generalPoolBytes > 0 {
		if a.liveItems == 0 {
			a.clearNeedsFloorLocked()
			a.clearNeedsFairLocked()
		}
		granted := a.grantedBytes.Load()
		if slack := granted - a.usedGeneralBytes; slack > 0 {
			a.grantedBytes.Add(-slack)
			b.returnGeneral(slack)
			a.syncBudgetActiveLocked()
		}
	}
	return freedBytes
}

// Stats returns a point-in-time snapshot of live items, backing slab memory,
// budget credits, and rejection counters.
func (a *Arena) Stats() ArenaStats {
	a.mu.Lock()
	st := ArenaStats{
		LiveItems:          a.liveItems,
		LiveBytes:          a.liveBytes,
		AllocatedBytes:     a.allocatedBytes,
		AllocatedChunks:    a.allocatedChunks,
		GrantedBytes:       a.grantedBytes.Load(),
		HeadroomBytes:      a.headroomUsedBytes.Load(),
		RejectsGeneral:     a.rejectsGeneral.Load(),
		RejectsTenantCap:   a.rejectsTenantCap.Load(),
		ZeroColdAllocBytes: 0,
	}
	a.mu.Unlock()
	return st
}

// Close detaches the Arena from its ElasticArenaBudget (returning all credits
// and L1 reservations cleanly) and releases all backing slabs and jumbo slices.
// Idempotent and panic-safe.
func (a *Arena) Close() {
	if a == nil {
		return
	}
	// Store closed before loading budgetPtr so a concurrent Register (which
	// stores budgetPtr before checking IsClosed) cannot miss Close.
	a.closed.Store(true)
	if b := a.budgetPtr.Load(); b != nil {
		b.Unregister(a)
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	for classIdx := range a.classes {
		cs := &a.classes[classIdx]
		for i := range cs.slabs {
			cs.slabs[i].data = nil
			cs.slabs[i].meta = nil
			cs.slabs[i].freeMask = 0
			cs.slabs[i].liveCount = 0
			cs.slabs[i].listPos = -1
			cs.slabs[i].inPartial = false
			cs.slabs[i].inIdle = false
		}
		cs.partial = nil
		cs.idle = nil
		cs.dropped = nil
	}
	for i := range a.jumbos {
		a.jumbos[i].data = nil
		a.jumbos[i].occupied = false
	}
	a.freeJumbo = nil
	a.deferredFrees = nil
	a.deferredFreeSet = nil
	a.snapPins = 0
	a.liveItems = 0
	a.liveBytes = 0
	a.allocatedBytes = 0
	a.allocatedChunks = 0
	a.usedGeneralBytes = 0
	a.usedHeadroomBytes = 0
	a.usedBypassBytes = 0
	a.bypassUsedBytes.Store(0)
	clear(a.l1Bytes)
	clear(a.l1Counters)
}

// Budget coordination helpers (called under Arena.mu or off ElasticArenaBudget.mu).

func (a *Arena) syncBudgetActiveLocked() {
	b := a.budget
	if b == nil || b.generalPoolBytes <= 0 {
		return
	}
	wantActive := a.grantedBytes.Load() > 0 || a.needsFloor.Load() || a.needsFair.Load()
	if wantActive {
		if a.budgetActive.CompareAndSwap(false, true) {
			b.activeArenas.Add(1)
		}
	} else {
		if a.budgetActive.CompareAndSwap(true, false) {
			b.activeArenas.Add(-1)
		}
	}
}

func (a *Arena) clearBudgetActiveLocked() {
	if a.budgetActive.CompareAndSwap(true, false) {
		if a.budget != nil {
			a.budget.activeArenas.Add(-1)
		}
	}
}

func (a *Arena) markNeedsFloorLocked(b *ElasticArenaBudget) {
	if b == nil {
		return
	}
	if a.needsFloor.CompareAndSwap(false, true) {
		b.floorNeedCount.Add(1)
	}
	a.syncBudgetActiveLocked()
}

func (a *Arena) clearNeedsFloorLocked() {
	if a.needsFloor.CompareAndSwap(true, false) {
		if a.budget != nil {
			a.budget.floorNeedCount.Add(-1)
		}
	}
	a.syncBudgetActiveLocked()
}

func (a *Arena) clearNeedsFloorIfSatisfied(b *ElasticArenaBudget, floor int64) {
	a.mu.Lock()
	if a.budget == b && a.grantedBytes.Load() >= floor {
		a.clearNeedsFloorLocked()
	}
	a.mu.Unlock()
}

func (a *Arena) markNeedsFairLocked(b *ElasticArenaBudget) {
	if b == nil {
		return
	}
	if a.needsFair.CompareAndSwap(false, true) {
		b.fairNeedCount.Add(1)
	}
	a.syncBudgetActiveLocked()
}

func (a *Arena) clearNeedsFairLocked() {
	if a.needsFair.CompareAndSwap(true, false) {
		if a.budget != nil {
			a.budget.fairNeedCount.Add(-1)
		}
	}
	a.syncBudgetActiveLocked()
}

func (a *Arena) clearNeedsFairIfSatisfied(b *ElasticArenaBudget, fair int64) {
	a.mu.Lock()
	if a.budget == b && a.grantedBytes.Load() >= fair {
		a.clearNeedsFairLocked()
	}
	a.mu.Unlock()
}

func (a *Arena) generalCapLocked() int64 {
	if a.maxBytes <= 0 {
		return 0
	}
	return max(int64(0), a.maxBytes-a.usedHeadroomBytes-a.usedBypassBytes)
}

func (a *Arena) generalCapAtomic() int64 {
	if a.maxBytes <= 0 {
		return 0
	}
	return max(int64(0), a.maxBytes-a.headroomUsedBytes.Load()-a.bypassUsedBytes.Load())
}

func (a *Arena) clearNeedsFairIfSatisfiedOrHasSlack(b *ElasticArenaBudget, fair int64) {
	a.mu.Lock()
	if a.budget == b {
		granted := a.grantedBytes.Load()
		if granted >= fair || a.usedGeneralBytes < granted || (a.maxBytes > 0 && granted >= a.generalCapLocked()) {
			a.clearNeedsFairLocked()
		}
	}
	a.mu.Unlock()
}

func (a *Arena) attachBudget(b *ElasticArenaBudget) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed.Load() {
		return false
	}
	if a.budget == b {
		return true
	}
	if a.liveItems > 0 || a.usedGeneralBytes != 0 || a.usedHeadroomBytes != 0 || a.usedBypassBytes != 0 || a.budget != nil {
		// Only empty, unattached arenas with zero live usage may register.
		return false
	}
	// Store budgetPtr before re-checking closed so a concurrent Close (which
	// stores closed before loading budgetPtr) cannot miss this registration.
	a.budgetPtr.Store(b)
	if a.closed.Load() {
		a.budgetPtr.Store(nil)
		return false
	}
	a.budget = b
	a.grantedBytes.Store(0)
	a.headroomUsedBytes.Store(0)
	return true
}

func (a *Arena) detachBudget(b *ElasticArenaBudget) (drainedGen, drainedHead, liveGen, liveHead int64) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.budget != b {
		return 0, 0, 0, 0
	}
	a.clearNeedsFloorLocked()
	a.clearNeedsFairLocked()
	a.clearBudgetActiveLocked()

	if b.tracksL1() {
		for l1, n := range a.l1Bytes {
			if n > 0 {
				b.releaseL1Counter(l1, a.l1Counters[l1], n)
			}
		}
	}
	clear(a.l1Bytes)
	clear(a.l1Counters)

	drainedGen = a.grantedBytes.Swap(0)
	drainedHead = a.headroomUsedBytes.Swap(0)
	liveGen = a.usedGeneralBytes
	liveHead = a.usedHeadroomBytes
	// Preserve detached live usage in usedGeneralBytes so subsequent Free calls
	// while detached bring usedGeneralBytes back to exact 0.
	a.usedGeneralBytes = liveGen + liveHead
	a.usedHeadroomBytes = 0
	a.budget = nil
	a.budgetPtr.Store(nil)
	return drainedGen, drainedHead, liveGen, liveHead
}

func (a *Arena) grantGeneralCredits(b *ElasticArenaBudget, n int64, credited *int64) int64 {
	if n <= 0 {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed.Load() || a.budget != b {
		return 0
	}
	cur := a.grantedBytes.Load()
	accept := n
	if a.maxBytes > 0 {
		availCap := a.generalCapLocked() - cur
		if availCap <= 0 {
			a.clearNeedsFloorLocked()
			a.clearNeedsFairLocked()
			return 0
		}
		if accept > availCap {
			accept = availCap
		}
	}
	if accept <= 0 {
		return 0
	}
	newGranted := a.grantedBytes.Add(accept)
	b.inFlightBytes.Add(-accept)
	if credited != nil {
		*credited = accept
	}
	floor := b.EffectiveFloorBytes()
	fair := b.FairShareBytes()
	if a.maxBytes > 0 {
		capLimit := a.generalCapLocked()
		floor = min(floor, capLimit)
		fair = min(fair, capLimit)
	}
	if newGranted >= floor {
		a.clearNeedsFloorLocked()
	}
	if newGranted >= fair {
		a.clearNeedsFairLocked()
	}
	a.syncBudgetActiveLocked()
	return accept
}

func (a *Arena) reclaimUnusedSlack(b *ElasticArenaBudget, need, donorFloor int64, reclaimedOut *int64) int64 {
	if need <= 0 {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.closed.Load() || a.budget != b {
		return 0
	}
	granted := a.grantedBytes.Load()
	excess := granted - donorFloor
	if excess <= 0 {
		return 0
	}
	slack := granted - a.usedGeneralBytes
	if slack <= 0 {
		return 0
	}
	take := min(need, min(excess, slack))
	if take <= 0 {
		return 0
	}
	a.grantedBytes.Add(-take)
	a.syncBudgetActiveLocked()
	b.inFlightBytes.Add(take)
	if reclaimedOut != nil {
		*reclaimedOut += take
	}
	return take
}

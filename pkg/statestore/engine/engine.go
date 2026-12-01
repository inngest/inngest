package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/oklog/ulid/v2"
)

// ErrEngineClosed is returned when operating on a closed Engine. It aliases
// ErrArenaClosed so callers checking either sentinel match.
var ErrEngineClosed = ErrArenaClosed

// Option configures an Engine instance.
type Option func(*engineConfig)

type engineConfig struct {
	clock               sys.Clock
	arenaBytes          int
	maxRuns             int
	numSprigs           int
	tombstoneTTLSec     uint32
	poisonOnFree        bool
	pauseDeleter        sys.PauseDeleteRecorder
	reclaimHook         ReclaimFunc
	canReclaimTombstone func(slotIdx uint32, ent *RunIndexEntry) bool
	maxIdemEntries      int
	maxClaimEntries     int
	maxOverflowBytes    int64
	preFault            bool
}

// WithClock injects a deterministic or real Clock (defaults to sys.NewRealClock()).
func WithClock(clock sys.Clock) Option {
	return func(c *engineConfig) { c.clock = clock }
}

// WithArenaBytes sets the contiguous anonymous mmap slab arena size (rounded up
// to a multiple of 4 MB; defaults to DefaultArenaBytes = 512 MiB).
func WithArenaBytes(bytes int) Option {
	return func(c *engineConfig) { c.arenaBytes = bytes }
}

// WithMaxRuns sets the off-heap RunIndex capacity (defaults to DefaultMaxRuns).
func WithMaxRuns(n int) Option {
	return func(c *engineConfig) { c.maxRuns = n }
}

// WithNumSprigs sets the number of lock-striped RunIndex sprigs (rounded up to
// a power of 2; defaults to DefaultIndexSprigs = 128).
func WithNumSprigs(n int) Option {
	return func(c *engineConfig) { c.numSprigs = n }
}

// WithTombstoneTTL sets the RunIndex tombstone retention window before a
// tombstone slot may be recycled.
func WithTombstoneTTL(d time.Duration) Option {
	return func(c *engineConfig) {
		if d > 0 {
			sec := uint64(d / time.Second)
			if sec == 0 {
				sec = 1
			}
			if sec > math.MaxUint32 {
				sec = math.MaxUint32
			}
			c.tombstoneTTLSec = uint32(sec)
		}
	}
}

// WithPoisonOnFree enables 0xDEADBEEF poison-filling of freed off-heap slab
// chunks and write-after-free validation on re-allocation.
func WithPoisonOnFree(enabled bool) Option {
	return func(c *engineConfig) { c.poisonOnFree = enabled }
}

// WithPauseDeleter attaches a PauseDeleteRecorder invoked on Delete unless
// statev2.WithIsMigration() is passed.
func WithPauseDeleter(pd sys.PauseDeleteRecorder) Option {
	return func(c *engineConfig) { c.pauseDeleter = pd }
}

// WithReclaimHook installs a deferred-reclamation callback for detached hot
// slab chunks (used by M3 replication to defer free until Delete.LSN <= committedLSN).
func WithReclaimHook(fn ReclaimFunc) Option {
	return func(c *engineConfig) { c.reclaimHook = fn }
}

// WithCanReclaimTombstone installs an optional M2/M3 hook consulted before
// recycling a tombstoned RunIndex slot.
func WithCanReclaimTombstone(fn func(slotIdx uint32, ent *RunIndexEntry) bool) Option {
	return func(c *engineConfig) { c.canReclaimTombstone = fn }
}

// WithMaxIdemEntries sets the off-heap idempotency store capacity (defaults to
// max(4*maxRuns, 262,144)).
func WithMaxIdemEntries(n int) Option {
	return func(c *engineConfig) { c.maxIdemEntries = n }
}

// WithMaxClaimEntries sets the off-heap finalization claim store capacity
// (defaults to max(4*maxRuns, 262,144)).
func WithMaxClaimEntries(n int) Option {
	return func(c *engineConfig) { c.maxClaimEntries = n }
}

// WithMaxOverflowBytes bounds total slab bytes assignable to overflow size
// classes (Class 4: 1 MB, Class 5: 4 MB). Zero disables the cap.
func WithMaxOverflowBytes(n int64) Option {
	return func(c *engineConfig) { c.maxOverflowBytes = n }
}

// WithPreFault touches one byte per OS page of the off-heap RunIndex,
// idemStore, and claimStore anonymous mmap regions during New so first-write
// page faults occur at startup rather than on the hot request path (default false).
func WithPreFault(enabled bool) Option {
	return func(c *engineConfig) { c.preFault = enabled }
}

// Engine is the single-shard off-heap hot storage engine (Milestone 1).
// It stores its 64-byte RunIndex entries, auxiliary idempotency/claim tables,
// and all run payload chunks in anonymous mmap arenas with zero Go GC pointers
// per run, and implements the complete statev2.RunService,
// statev2.FinalizationClaimAdapter, statev2.MetadataSizeIncrementer, and
// sys.ConservationReporter contracts.
//
// Lock ordering (strictly acyclic):
//
//	lifecycleMu (stripe RLock, or Close LockAll 0..15) -> idemStripe.mu -> indexSprig.mu -> SlabAllocator locks
type Engine struct {
	lifecycleMu  stripedRWMutex
	clock        sys.Clock
	alloc        *SlabAllocator
	index        *RunIndex
	idem         *idemStore
	claims       *claimStore
	pauseDeleter sys.PauseDeleteRecorder
	reclaimHook  ReclaimFunc
	closed       atomic.Bool
}

var (
	_ statev2.RunService               = (*Engine)(nil)
	_ statev2.FinalizationClaimAdapter = (*Engine)(nil)
	_ statev2.MetadataSizeIncrementer  = (*Engine)(nil)
	_ sys.ConservationReporter         = (*Engine)(nil)
)

func defaultAuxCapForMaxRuns(maxRuns int) int {
	capN := defaultAuxMaxEntries
	if maxRuns > 0 {
		if maxRuns > maxAuxEntries/4 {
			return maxAuxEntries
		}
		if 4*maxRuns > capN {
			capN = 4 * maxRuns
		}
	}
	return capN
}

// New constructs an off-heap hot Engine with the provided options.
func New(opts ...Option) (*Engine, error) {
	cfg := engineConfig{
		arenaBytes:      DefaultArenaBytes,
		maxRuns:         DefaultMaxRuns,
		numSprigs:       DefaultIndexSprigs,
		tombstoneTTLSec: DefaultTombstoneTTLSec,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.clock == nil {
		cfg.clock = sys.NewRealClock()
	}

	alloc, err := NewSlabAllocatorWithConfig(SlabConfig{
		ArenaBytes:       cfg.arenaBytes,
		PoisonOnFree:     cfg.poisonOnFree,
		MaxOverflowBytes: cfg.maxOverflowBytes,
	})
	if err != nil {
		return nil, err
	}
	idx, err := NewRunIndex(cfg.maxRuns, cfg.numSprigs, cfg.tombstoneTTLSec)
	if err != nil {
		_ = alloc.Close()
		return nil, err
	}
	idx.CanReclaimTombstone = cfg.canReclaimTombstone

	idemCap := cfg.maxIdemEntries
	if idemCap == 0 {
		idemCap = defaultAuxCapForMaxRuns(cfg.maxRuns)
	}
	idem, err := newIdemStoreWithCap(idemCap)
	if err != nil {
		_ = idx.Close()
		_ = alloc.Close()
		return nil, err
	}

	claimCap := cfg.maxClaimEntries
	if claimCap == 0 {
		claimCap = defaultAuxCapForMaxRuns(cfg.maxRuns)
	}
	claims, err := newClaimStoreWithCap(claimCap)
	if err != nil {
		_ = idem.Close()
		_ = idx.Close()
		_ = alloc.Close()
		return nil, err
	}

	if cfg.preFault {
		idx.PreFault()
		idem.PreFault()
		claims.PreFault()
	}

	return &Engine{
		clock:        cfg.clock,
		alloc:        alloc,
		index:        idx,
		idem:         idem,
		claims:       claims,
		pauseDeleter: cfg.pauseDeleter,
		reclaimHook:  cfg.reclaimHook,
	}, nil
}

// Close releases all anonymous mmap regions owned by the Engine after waiting
// for all in-flight operations to complete. It is idempotent and safe to call
// concurrently with any Engine method.
func (e *Engine) Close() error {
	e.lifecycleMu.LockAll()
	defer e.lifecycleMu.UnlockAll()

	if e.closed.Swap(true) {
		return nil
	}
	var firstErr error
	if err := e.index.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := e.alloc.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := e.idem.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	if err := e.claims.Close(); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

// ResourceStats implements sys.ConservationReporter for exact leak detection.
func (e *Engine) ResourceStats() sys.ResourceStats {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return sys.ResourceStats{}
	}
	return sys.ResourceStats{
		LiveRuns:           e.index.LiveRuns(),
		AllocatedHotChunks: e.alloc.AllocatedChunks(),
	}
}

// SlabStats returns detailed slab arena statistics.
func (e *Engine) SlabStats() SlabStats {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return SlabStats{}
	}
	return e.alloc.Stats()
}

// IdemStats returns point-in-time occupancy, capacity, and fail-closed
// rejection statistics for the off-heap idempotency store.
func (e *Engine) IdemStats() AuxStats {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return AuxStats{}
	}
	return e.idem.Stats()
}

// ClaimStats returns point-in-time occupancy, capacity, and fail-closed
// rejection statistics for the off-heap finalization claim store.
func (e *Engine) ClaimStats() AuxStats {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return AuxStats{}
	}
	return e.claims.Stats()
}

// ReleaseIdleMemory drains allocator local caches and advises excess free
// 4 MB slabs beyond keepFreeSlabs back to the OS, returning the number of
// slabs newly advised.
func (e *Engine) ReleaseIdleMemory(keepFreeSlabs int) int {
	e.lifecycleMu.RLock(0)
	defer e.lifecycleMu.RUnlock(0)
	if e.closed.Load() {
		return 0
	}
	return e.alloc.ReleaseIdleSlabs(keepFreeSlabs)
}

// IndexLookup returns a copy of the off-heap RunIndexEntry for runID (for
// inspection and testing).
func (e *Engine) IndexLookup(runID ulid.ULID) (RunIndexEntry, bool) {
	stripe := uint32(e.index.SprigFor(runID))
	e.lifecycleMu.RLock(stripe)
	defer e.lifecycleMu.RUnlock(stripe)
	if e.closed.Load() {
		return RunIndexEntry{}, false
	}
	return e.index.Lookup(runID)
}

// VisitStepChunks invokes fn for each raw off-heap step chunk belonging to id
// while holding lifecycleMu.RLock and the run's sprig RLock. For small runs
// whose framed steps reside inline inside HeadChunk, VisitStepChunks synthesizes
// a single framed chunk buffer with the standard 16-byte chunk header so callers
// observe uniform step-chunk framing regardless of inline vs external layout.
// Ready for M2 cold flushing and M3 writev replication.
func (e *Engine) VisitStepChunks(id statev2.ID, fn func(chunk []byte, used int) error) error {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	sp, bi, ok := e.index.tryRLockSprig(id.RunID)
	if !ok {
		return ErrEngineClosed
	}
	defer sp.mu.RUnlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return statev2.ErrRunNotFound
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return err
	}
	if hdr.StepHeadHandle == InvalidHandle {
		if hdr.InlineStepsLen == 0 {
			return nil
		}
		var synthetic [4 << 10]byte
		used := chunkHeaderSize + int(hdr.InlineStepsLen)
		binary.LittleEndian.PutUint64(synthetic[0:8], 0)
		binary.LittleEndian.PutUint32(synthetic[8:12], uint32(used))
		binary.LittleEndian.PutUint32(synthetic[12:16], stepChunkNormal)
		copy(synthetic[chunkHeaderSize:used], inlineStepsSlice(headChunk, &hdr))
		return fn(synthetic[:used], used)
	}
	cur := hdr.StepHeadHandle
	for hops := 0; cur != InvalidHandle; hops++ {
		if hops >= maxChainHops {
			return ErrCorruptFrame
		}
		chunk, err := e.alloc.SliceHint(cur, hint)
		if err != nil {
			return err
		}
		if len(chunk) < chunkHeaderSize {
			return ErrCorruptFrame
		}
		next := SlabHandle(binary.LittleEndian.Uint64(chunk[0:8]))
		used := int(binary.LittleEndian.Uint32(chunk[8:12]))
		if used < chunkHeaderSize || used > len(chunk) {
			return ErrCorruptFrame
		}
		if err := fn(chunk, used); err != nil {
			return err
		}
		cur = next
	}
	return nil
}

func (e *Engine) nowMS() int64 { return e.clock.NowMS() }

func (e *Engine) nowSec() uint32 {
	ms := e.clock.NowMS()
	if ms <= 0 {
		return 0
	}
	return uint32(ms / 1000)
}

// invokeReclaimHook runs an installed deferred ReclaimFunc OUTSIDE lifecycleMu
// so synchronous or deferred release() calls can safely acquire lifecycleMu.RLock
// without risking recursive-RLock deadlocks with concurrent Close().
func (e *Engine) invokeReclaimHook(runID ulid.ULID, gen uint32, head SlabHandle) {
	if head == InvalidHandle || e.reclaimHook == nil {
		return
	}
	hint := uint32(e.index.SprigFor(runID))
	var done atomic.Bool
	release := func() {
		if !done.CompareAndSwap(false, true) {
			return
		}
		e.lifecycleMu.RLock(hint)
		defer e.lifecycleMu.RUnlock(hint)
		if e.closed.Load() {
			return
		}
		freeRunChunks(e.alloc, head, hint)
	}
	e.reclaimHook(runID, gen, release)
}

// hotHeadLocked resolves the hot slab HeadChunk for an index entry while its
// sprig lock is held, providing a single M2 tier-dispatch seam for hot,
// flushing, cold-with-hot-delta, and cold-only runs.
func (e *Engine) hotHeadLocked(ent *RunIndexEntry, hint uint32) (SlabHandle, []byte, error) {
	switch ent.TierState {
	case TierHot, TierColdWithHotDelta, TierFlushing:
		h := SlabHandle(ent.HotHandle)
		if h == InvalidHandle {
			return InvalidHandle, nil, ErrInvalidHandle
		}
		chunk, err := e.alloc.SliceHint(h, hint)
		if err != nil {
			return InvalidHandle, nil, err
		}
		return h, chunk, nil
	case TierCold:
		// M2 seam: cold-only run has no hot HeadChunk resident in DRAM.
		return InvalidHandle, nil, ErrInvalidHandle
	case TierEmpty, TierTombstone:
		return InvalidHandle, nil, statev2.ErrRunNotFound
	default:
		return InvalidHandle, nil, ErrInvalidHandle
	}
}

// --- statev2.RunService: Create / Delete / Exists / LookupIdempotency ---

// Create atomically initializes a run and its 24h idempotency entry.
//
// Intentional differences from legacy multi-key Redis:
//   - StateSize for CreateState.StepInputs counts raw marshaled input bytes
//     (matching Scylla & sim.Oracle) rather than Redis's {"input":...} wrapper.
//   - Duplicate Steps/StepInputs within CreateState are deduplicated cleanly,
//     and ErrIdentifierExists/ErrIdentifierTombstone never pollute existing state.
//   - Fail-closed: if the off-heap idempotency stripe is full of unexpired
//     entries, Create rolls back all allocations and returns ErrIdemFull.
func (e *Engine) Create(_ context.Context, s statev2.CreateState) (statev2.State, error) {
	id := s.Metadata.ID
	lockStripe := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(lockStripe)
	defer e.lifecycleMu.RUnlock(lockStripe)
	if e.closed.Load() {
		return statev2.State{}, ErrEngineClosed
	}
	if len(s.Events) > 0 && s.SerializedEvents.Len() > 0 {
		return statev2.State{}, errors.New("engine: CreateState must not specify both Events and SerializedEvents")
	}

	// Perform all event validation, marshaling, length checks, and binary
	// encoding BEFORE acquiring idemStripe.mu or sprig.mu (MetaAux, Events,
	// StepInputs, and Steps are all independent of RunID).
	evts, eventSize, err := normalizeEvents(s.MaterializeEvents())
	if err != nil {
		return statev2.State{}, err
	}
	if uint64(eventSize) > math.MaxUint32 {
		return statev2.State{}, ErrChunkTooLarge
	}
	encodedEventsLen, err := encodedEventsSize(evts)
	if err != nil {
		return statev2.State{}, err
	}

	metaAux, err := encodeMetaAux(&s.Metadata.Config, nil)
	if err != nil {
		return statev2.State{}, err
	}

	// Pre-encode events into a contiguous buffer only when they will spill out
	// of HeadChunk's inline region; inline events encode directly into HeadChunk
	// with zero Go heap allocations.
	inlineMetaLen := 0
	if len(metaAux) <= headChunkInlineCap {
		inlineMetaLen = len(metaAux)
	}
	var spilledEvents []byte
	if encodedEventsLen > headChunkInlineCap-inlineMetaLen {
		spilledEvents, err = encodeEvents(evts)
		if err != nil {
			return statev2.State{}, err
		}
	}

	var stepInputs map[string]json.RawMessage
	stateSize := int64(eventSize)
	if len(s.StepInputs) > 0 {
		stepInputs = make(map[string]json.RawMessage, len(s.StepInputs))
		for _, st := range s.StepInputs {
			raw, err := json.Marshal(st.Data)
			if err != nil {
				return statev2.State{}, fmt.Errorf("engine: marshal step input: %w", err)
			}
			if prev, dup := stepInputs[st.ID]; dup {
				stateSize -= int64(len(prev))
			}
			stepInputs[st.ID] = raw
			stateSize += int64(len(raw))
		}
	}

	var encodedStepInputs []byte
	if len(stepInputs) > 0 {
		encodedStepInputs, err = encodeStepInputs(stepInputs)
		if err != nil {
			return statev2.State{}, err
		}
	}

	type marshaledStep struct {
		id  string
		raw []byte
	}
	var steps []marshaledStep
	if len(s.Steps) > 0 {
		steps = make([]marshaledStep, 0, len(s.Steps))
		seenSteps := make(map[string]int, len(s.Steps))
		for _, st := range s.Steps {
			if len(st.ID) > math.MaxUint16 {
				return statev2.State{}, fmt.Errorf("engine: stepID length %d exceeds uint16", len(st.ID))
			}
			raw, err := json.Marshal(st.Data)
			if err != nil {
				return statev2.State{}, fmt.Errorf("engine: marshal step: %w", err)
			}
			if prevIdx, dup := seenSteps[st.ID]; dup {
				stateSize -= int64(len(steps[prevIdx].raw))
				steps[prevIdx].raw = raw
				stateSize += int64(len(raw))
				continue
			}
			if prevIn, hadIn := stepInputs[st.ID]; hadIn {
				stateSize -= int64(len(prevIn))
			}
			seenSteps[st.ID] = len(steps)
			steps = append(steps, marshaledStep{id: st.ID, raw: raw})
			stateSize += int64(len(raw))
		}
	}
	if stateSize < 0 || stateSize > math.MaxUint32 {
		return statev2.State{}, fmt.Errorf("engine: invalid StateSize %d", stateSize)
	}

	nowMS := e.nowMS()
	nowSec := uint32(max(nowMS/1000, 0))
	idemKeyStr := s.Metadata.Config.Idempotency
	hint := lockStripe

	// Refuse direct resurrection of a deleted RunID within its 24h tombstone
	// window. If the ULID is fresh (< tombstoneTTL - 1s) and this sprig has
	// never evicted a within-TTL tombstone early, any prior delete is guaranteed
	// to still be TierTombstone in RunIndex (checked under sp.mu below), so we
	// skip the extra isRunDeleted lock+lookup on the hot Create path.
	ulidMS := id.RunID.Time()
	ttlMS := int64(e.index.tombstoneTTLSec) * 1000
	if ulidMS > uint64(math.MaxInt64) || nowMS < int64(ulidMS) || nowMS-int64(ulidMS) >= ttlMS-1000 || e.index.HadEarlyTombEviction(id.RunID) {
		if e.idem.isRunDeleted(id.RunID, nowMS) {
			return tombstoneState(s.Metadata, id.RunID), state.ErrIdentifierTombstone
		}
	}

	// Lock ordering invariant: ALWAYS acquire idemStripe.mu BEFORE sprig.mu to
	// eliminate any possibility of AB-BA lock inversion. Both explicit keys and
	// empty Config.Idempotency == "" are protected by 24h tombstones.
	var (
		stripe              *idemStripe
		ik                  idemKey
		hadClaim            bool
		checkedDeleted      bool
		checkedDeletedRunID ulid.ULID
	)
	for {
		stripe, ik = e.idem.lockStripeForRun(id.Tenant.AccountID, id.FunctionID, id.RunID, idemKeyStr)
		hadClaim = false
		existing := stripe.getActiveLocked(ik, nowMS)
		if existing == nil {
			break
		}
		if existing.isTombstone {
			origRunID := existing.runID
			stripe.mu.Unlock()
			return tombstoneState(s.Metadata, origRunID), state.ErrIdentifierTombstone
		}
		// Check whether the claimed RunID exists or was tombstoned in RunIndex.
		existRunID := existing.runID
		existHint := uint32(e.index.SprigFor(existRunID))
		sp, bi, ok := e.index.tryRLockSprig(existRunID)
		if !ok {
			stripe.mu.Unlock()
			return statev2.State{}, ErrEngineClosed
		}
		_, ent, found := sp.findLocked(bi, existRunID)
		if found {
			if ent.IsLive() {
				st, err := e.buildStateForEntryLocked(ent, existHint)
				sp.mu.RUnlock()
				stripe.mu.Unlock()
				if err != nil {
					return statev2.State{}, err
				}
				return st, state.ErrIdentifierExists
			}
			if ent.TierState == TierTombstone {
				sp.mu.RUnlock()
				existing.isTombstone = true
				stripe.mu.Unlock()
				return tombstoneState(s.Metadata, existRunID), state.ErrIdentifierTombstone
			}
		}
		sp.mu.RUnlock()

		// Before phantom claim recovery, verify existRunID was not deleted within 24h
		// (e.g. Create(r1,"K") -> Migrate(r1,"K2") -> Delete(r1) -> >5m). Release
		// stripe.mu first because domainDeletedRun hashes to a different stripe.
		if !checkedDeleted || checkedDeletedRunID != existRunID {
			stripe.mu.Unlock()
			if e.idem.isRunDeleted(existRunID, nowMS) {
				stripe.mu.Lock()
				if cur := stripe.getActiveLocked(ik, nowMS); cur != nil && cur.runID == existRunID {
					cur.isTombstone = true
				}
				stripe.mu.Unlock()
				return tombstoneState(s.Metadata, existRunID), state.ErrIdentifierTombstone
			}
			checkedDeleted = true
			checkedDeletedRunID = existRunID
			continue
		}

		// Phantom idempotency claim recovery (matching oracle.go & Section 6):
		// claim points to a missing (non-deleted) run, so create under existRunID.
		if idemKeyStr != "" {
			id.RunID = existRunID
			s.Metadata.ID.RunID = existRunID
			hint = existHint
		}
		hadClaim = true
		break
	}
	sp, bi, ok := e.index.tryLockSprig(id.RunID)
	if !ok {
		stripe.mu.Unlock()
		return statev2.State{}, ErrEngineClosed
	}

	reuseSlot := NilSlot
	if existingSlot, existingEnt, found := sp.findLocked(bi, id.RunID); found {
		if existingEnt.IsLive() {
			st, err := e.buildStateForEntryLocked(existingEnt, hint)
			sp.mu.Unlock()
			stripe.mu.Unlock()
			if err != nil {
				return statev2.State{}, err
			}
			return st, state.ErrIdentifierExists
		}
		if existingEnt.TierState == TierTombstone {
			expired := nowSec >= existingEnt.LastTouchSec && nowSec-existingEnt.LastTouchSec >= e.index.tombstoneTTLSec
			if !expired || !sp.canReclaimLocked(existingSlot, existingEnt) {
				sp.mu.Unlock()
				stripe.mu.Unlock()
				return tombstoneState(s.Metadata, id.RunID), state.ErrIdentifierTombstone
			}
			reuseSlot = existingSlot
		}
	}

	slot := NilSlot
	if reuseSlot == NilSlot {
		slot, err = sp.allocSlotLocked(nowSec, e.index.tombstoneTTLSec)
		if err != nil {
			sp.mu.Unlock()
			stripe.mu.Unlock()
			return statev2.State{}, err
		}
	}

	// Build off-heap HeadChunk and any needed linked chunks.
	headH, headChunk, err := e.alloc.AllocClassHint(0, hint)
	if err != nil {
		if reuseSlot == NilSlot {
			sp.entries[slot] = RunIndexEntry{NextSlot: sp.freeHead}
			sp.freeHead = slot
		}
		sp.mu.Unlock()
		stripe.mu.Unlock()
		return statev2.State{}, err
	}

	hdr := hotRunHeader{
		RunID:           id.RunID,
		FunctionID:      id.FunctionID,
		AppID:           id.Tenant.AppID,
		EnvID:           id.Tenant.EnvID,
		AccountID:       id.Tenant.AccountID,
		FunctionVersion: int64(s.Metadata.Config.FunctionVersion),
		RequestVersion:  int64(s.Metadata.Config.RequestVersion),
		MetadataSize:    int64(s.Metadata.Metrics.MetadataSize),
		EventSize:       uint32(eventSize),
		StateSize:       uint32(stateSize),
		StepCount:       uint32(len(steps)),
	}
	if s.Metadata.Config.HasAI {
		hdr.Flags |= hdrFlagHasAI
	}
	if s.Metadata.Config.ForceStepPlan {
		hdr.Flags |= hdrFlagForceStepPlan
	}
	if !s.Metadata.Config.StartedAt.IsZero() {
		hdr.StartedAtMS = s.Metadata.Config.StartedAt.UnixMilli()
		hdr.Flags |= hdrFlagStartedAtSet
	}
	if !s.Metadata.Config.ScheduledAt.IsZero() {
		hdr.ScheduledAtMS = s.Metadata.Config.ScheduledAt.UnixMilli()
		hdr.Flags |= hdrFlagScheduledAtSet
	}

	cleanupOnErr := func() {
		hdr.encode(headChunk)
		freeRunChunks(e.alloc, headH, hint)
		if reuseSlot == NilSlot {
			sp.entries[slot] = RunIndexEntry{NextSlot: sp.freeHead}
			sp.freeHead = slot
		}
		sp.mu.Unlock()
		stripe.mu.Unlock()
	}

	// Store immutable MetaAux and Events inline inside HeadChunk when they fit.
	inlineOff := hotRunHeaderSize
	if len(metaAux) > 0 {
		if len(metaAux) <= headChunkInlineCap {
			copy(headChunk[inlineOff:inlineOff+len(metaAux)], metaAux)
			hdr.InlineMetaAuxLen = uint16(len(metaAux))
			inlineOff += len(metaAux)
		} else {
			mh, err := writeBlobChain(e.alloc, metaAux, hint)
			if err != nil {
				cleanupOnErr()
				return statev2.State{}, err
			}
			hdr.MetaAuxHandle = mh
		}
	}
	if encodedEventsLen > 0 {
		remInline := (4 << 10) - inlineOff
		if encodedEventsLen <= remInline {
			encodeEventsInto(headChunk[inlineOff:inlineOff+encodedEventsLen], evts)
			hdr.InlineEventsLen = uint16(encodedEventsLen)
		} else {
			eh, err := writeBlobChain(e.alloc, spilledEvents, hint)
			if err != nil {
				cleanupOnErr()
				return statev2.State{}, err
			}
			hdr.EventsHandle = eh
		}
	}

	if len(encodedStepInputs) > 0 {
		sih, err := writeBlobChain(e.alloc, encodedStepInputs, hint)
		if err != nil {
			cleanupOnErr()
			return statev2.State{}, err
		}
		hdr.StepInputsHandle = sih
	}

	// Store initial steps inline inside HeadChunk when they fit, promoting
	// seamlessly to external StepHead/StepDir/Stack chunks if they exceed inline bounds.
	for _, st := range steps {
		if err := e.appendStepAndStackLocked(headChunk, &hdr, st.id, st.raw, hint); err != nil {
			cleanupOnErr()
			return statev2.State{}, err
		}
	}

	hdr.encode(headChunk)

	// Reserve the fail-closed idempotency slot BEFORE publishing to RunIndex so
	// ErrIdemFull rolls back both the reserved slot and all slab chunks cleanly.
	if !hadClaim {
		if _, err := stripe.tryPutLocked(ik, id.RunID, false, nowMS); err != nil {
			cleanupOnErr()
			return statev2.State{}, err
		}
	}

	entry := RunIndexEntry{
		RunID:          id.RunID,
		HotHandle:      uint64(headH),
		Generation:     1,
		StateSize:      hdr.StateSize,
		LastTouchSec:   nowSec,
		MetadataSize:   clampUint32Cache(hdr.MetadataSize),
		StepCount:      satUint16(hdr.StepCount),
		ReqVersion:     clampInt16Cache(hdr.RequestVersion),
		TierState:      TierHot,
		Flags:          indexFlagsFromHeader(&hdr),
		StartedAtDelta: startedAtDeltaSec(id.RunID, hdr.StartedAtMS, hdr.Flags&hdrFlagStartedAtSet != 0),
	}
	if reuseSlot != NilSlot {
		sp.unlinkTombstoneLocked(reuseSlot)
		ent := &sp.entries[reuseSlot]
		nextSlot := ent.NextSlot
		newGen := ent.Generation + 1
		if newGen == 0 {
			newGen = 1
		}
		*ent = entry
		ent.NextSlot = nextSlot
		ent.Generation = newGen
		sp.syncMeta[reuseSlot] = SlotSyncMeta{}
	} else {
		sp.insertNewLocked(bi, slot, entry)
	}
	sp.liveCount.Store(sp.liveCount.Load() + 1)

	// Release both sprig.mu and idemStripe.mu BEFORE constructing the returned
	// statev2.State directly from the pre-encoded inputs (avoiding redundant
	// off-heap slab decoding under locks).
	sp.mu.Unlock()
	stripe.mu.Unlock()

	md := cloneMetadata(s.Metadata)
	md.ID = id
	if hdr.Flags&hdrFlagStartedAtSet != 0 {
		md.Config.StartedAt = time.UnixMilli(hdr.StartedAtMS).UTC()
	} else {
		md.Config.StartedAt = time.Time{}
	}
	if hdr.Flags&hdrFlagScheduledAtSet != 0 {
		md.Config.ScheduledAt = time.UnixMilli(hdr.ScheduledAtMS).UTC()
	} else {
		md.Config.ScheduledAt = time.Time{}
	}
	md.Metrics = statev2.RunMetrics{
		StateSize:          int(hdr.StateSize),
		EventSize:          int(hdr.EventSize),
		StepCount:          int(hdr.StepCount),
		MetadataSize:       int(hdr.MetadataSize),
		MetadataSizeLoaded: int(hdr.MetadataSize),
	}
	if len(steps) == 0 {
		md.Stack = []string{}
	} else {
		stack := make([]string, len(steps))
		for i, st := range steps {
			stack[i] = st.id
		}
		md.Stack = stack
	}

	var mergedSteps map[string]json.RawMessage
	if len(stepInputs) == 0 && len(steps) == 0 {
		mergedSteps = map[string]json.RawMessage{}
	} else {
		mergedSteps = make(map[string]json.RawMessage, len(stepInputs)+len(steps))
		for k, rawIn := range stepInputs {
			inBytes := rawIn
			if len(inBytes) == 0 {
				inBytes = []byte("null")
			}
			wrapped := make([]byte, 0, len(inBytes)+10)
			wrapped = append(wrapped, `{"input":`...)
			wrapped = append(wrapped, inBytes...)
			wrapped = append(wrapped, '}')
			mergedSteps[k] = wrapped
		}
		for _, st := range steps {
			mergedSteps[st.id] = st.raw
		}
	}

	return statev2.State{
		Metadata: md,
		Events:   evts,
		Steps:    mergedSteps,
	}, nil
}

// Delete removes a live run, tombstones its RunIndex slot and idempotency
// entries, and reclaims all off-heap chunks.
//
// Intentional differences from legacy multi-key Redis:
//   - Guards idempotency tombstoning with runID equality so deleting an old run
//     whose >24h key was reused never tombstones the newer run's key.
//   - Tombstones prior idempotency keys retained across Migrate key changes and
//     records a 24h deleted-run marker so deleted runs cannot be resurrected
//     after RunIndex's 5-minute tombstone retention window expires.
func (e *Engine) Delete(ctx context.Context, id statev2.ID, opts ...statev2.DeleteOption) error {
	dopts := statev2.ApplyDeleteOpts(opts)

	var (
		oldHandle    SlabHandle
		gen          uint32
		wasLive      bool
		hasHook      bool
		wasMigrated  bool
		tombstoned   bool
		delAcct      uuid.UUID
		prevIdemKeys []string
	)

	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	if e.closed.Load() {
		e.lifecycleMu.RUnlock(hint)
		return ErrEngineClosed
	}
	nowMS := e.nowMS()
	nowSec := uint32(max(nowMS/1000, 0))
	hasHook = e.reclaimHook != nil

	for {
		// Step 1: fast peek under sprig RLock to determine idempotency stripe.
		sp, bi, ok := e.index.tryRLockSprig(id.RunID)
		if !ok {
			e.lifecycleMu.RUnlock(hint)
			return ErrEngineClosed
		}
		_, ent, found := sp.findLocked(bi, id.RunID)
		if !found || !ent.IsLive() {
			sp.mu.RUnlock()
			break
		}
		peekAcct, peekFn, peekIdem, _, _, err := e.extractIdemInfoForEntryLocked(ent, id, hint)
		sp.mu.RUnlock()
		if err != nil {
			e.lifecycleMu.RUnlock(hint)
			return err
		}

		// Step 2: acquire canonical lock order idemStripe.mu -> sprig.mu so
		// RunIndex tombstoning and idemStore tombstoning are strictly atomic.
		st, ik := e.idem.lockStripeForRun(peekAcct, peekFn, id.RunID, peekIdem)
		sp, bi, ok = e.index.tryLockSprig(id.RunID)
		if !ok {
			st.mu.Unlock()
			e.lifecycleMu.RUnlock(hint)
			return ErrEngineClosed
		}
		slot, ent, found := sp.findLocked(bi, id.RunID)
		if !found || !ent.IsLive() {
			sp.mu.Unlock()
			st.mu.Unlock()
			break
		}
		curAcct, curFn, curIdem, curPrev, curMigrated, err := e.extractIdemInfoForEntryLocked(ent, id, hint)
		if err != nil {
			sp.mu.Unlock()
			st.mu.Unlock()
			e.lifecycleMu.RUnlock(hint)
			return err
		}
		if curAcct != peekAcct || curFn != peekFn || curIdem != peekIdem {
			// Concurrent Migrate changed idempotency metadata; re-acquire the
			// matching stripe in canonical order.
			sp.mu.Unlock()
			st.mu.Unlock()
			continue
		}

		oldHandle, gen = sp.markTombstoneLocked(slot, nowSec)
		if curMigrated {
			// Migrated runs may never have been created via Create on this node;
			// ensure a 24h tombstone exists without overwriting another run's key.
			_ = e.idem.ensureTombstoneKeyLocked(st, ik, id.RunID, nowMS)
			wasMigrated = true
		} else {
			tombstoned = e.idem.tombstoneKeyLocked(st, ik, id.RunID, nowMS)
		}
		delAcct = curAcct
		prevIdemKeys = curPrev
		wasLive = true
		sp.mu.Unlock()
		st.mu.Unlock()
		break
	}

	// Tombstone any prior idempotency keys retained across Migrate overwrites
	// one stripe at a time (zero multi-stripe lock ordering risk) and record a
	// 24h deleted-run marker for runs deleted within their idempotency window.
	if wasLive {
		for _, pk := range prevIdemKeys {
			if pk == "" {
				continue
			}
			pst, pik := e.idem.lockStripe(delAcct, pk)
			_ = e.idem.ensureTombstoneKeyLocked(pst, pik, id.RunID, nowMS)
			pst.mu.Unlock()
		}
		if wasMigrated || tombstoned {
			_ = e.idem.recordDeletedRun(id.RunID, nowMS)
		}
	}

	// Free immediately under lifecycleMu.RLock when no deferred reclaim hook is installed.
	if wasLive && oldHandle != InvalidHandle && !hasHook {
		freeRunChunks(e.alloc, oldHandle, hint)
	}
	e.lifecycleMu.RUnlock(hint)

	if wasLive && oldHandle != InvalidHandle && hasHook {
		e.invokeReclaimHook(id.RunID, gen, oldHandle)
	}
	if !dopts.IsMigration && e.pauseDeleter != nil {
		return e.pauseDeleter.DeletePausesForRun(ctx, id.RunID, id.Tenant.EnvID)
	}
	return nil
}

func (e *Engine) Exists(_ context.Context, id statev2.ID) (bool, error) {
	stripe := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(stripe)
	defer e.lifecycleMu.RUnlock(stripe)
	if e.closed.Load() {
		return false, ErrEngineClosed
	}
	sp, bi, ok := e.index.tryRLockSprig(id.RunID)
	if !ok {
		return false, ErrEngineClosed
	}
	_, ent, found := sp.findLocked(bi, id.RunID)
	live := found && ent.IsLive()
	sp.mu.RUnlock()
	return live, nil
}

func (e *Engine) LookupIdempotency(_ context.Context, id statev2.ID, key string) (*statev2.IdempotencyEntry, error) {
	stripe := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(stripe)
	defer e.lifecycleMu.RUnlock(stripe)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	return e.idem.lookup(id.Tenant.AccountID, key, e.nowMS()), nil
}

// --- Metadata mutations ---

func (e *Engine) UpdateMetadata(_ context.Context, id statev2.ID, config statev2.MutableConfig) error {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	nowSec := e.nowSec()
	sp, bi, ok := e.index.tryLockSprig(id.RunID)
	if !ok {
		return ErrEngineClosed
	}
	defer sp.mu.Unlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return statev2.ErrRunNotFound
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return err
	}

	hdr.RequestVersion = int64(config.RequestVersion)
	if config.ForceStepPlan {
		hdr.Flags |= hdrFlagForceStepPlan
	} else {
		hdr.Flags &^= hdrFlagForceStepPlan
	}
	if hdr.Flags&hdrFlagStartedAtSet == 0 && !config.StartedAt.IsZero() {
		hdr.StartedAtMS = config.StartedAt.UnixMilli()
		hdr.Flags |= hdrFlagStartedAtSet
	}
	if config.HasAI {
		hdr.Flags |= hdrFlagHasAI
	}
	hdr.encode(headChunk)

	ent.ReqVersion = clampInt16Cache(hdr.RequestVersion)
	ent.Flags = indexFlagsFromHeader(&hdr)
	ent.StartedAtDelta = startedAtDeltaSec(id.RunID, hdr.StartedAtMS, hdr.Flags&hdrFlagStartedAtSet != 0)
	bumpGeneration(ent)
	ent.LastTouchSec = nowSec
	return nil
}

// IncrementMetadataSize adjusts a live run's MetadataSize by delta (signed,
// allowing negative totals to match Redis HINCRBY semantics). Missing or
// deleted runs intentionally return statev2.ErrRunNotFound rather than creating
// an orphan metadata entry.
func (e *Engine) IncrementMetadataSize(_ context.Context, id statev2.ID, delta int) error {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	nowSec := e.nowSec()
	sp, bi, ok := e.index.tryLockSprig(id.RunID)
	if !ok {
		return ErrEngineClosed
	}
	defer sp.mu.Unlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return statev2.ErrRunNotFound
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return err
	}
	hdr.MetadataSize += int64(delta)
	hdr.encode(headChunk)

	ent.MetadataSize = clampUint32Cache(hdr.MetadataSize)
	bumpGeneration(ent)
	ent.LastTouchSec = nowSec
	return nil
}

// --- Steps & Pending ---

func (e *Engine) SaveStep(ctx context.Context, id statev2.ID, stepID string, data []byte) (bool, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return false, ErrEngineClosed
	}
	return e.saveStepLocked(ctx, id, stepID, data, hint)
}

func (e *Engine) saveStepLocked(ctx context.Context, id statev2.ID, stepID string, data []byte, hint uint32) (bool, error) {
	nowSec := e.nowSec()
	sp, bi, ok := e.index.tryLockSprig(id.RunID)
	if !ok {
		return false, ErrEngineClosed
	}
	defer sp.mu.Unlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return false, statev2.ErrRunNotFound
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return false, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return false, err
	}

	if existingData, exists, err := e.lookupStepDataLocked(headChunk, &hdr, stepID, hint); err != nil {
		return false, err
	} else if exists {
		if bytes.Equal(existingData, data) {
			// Parity with saveResponse.lua:30-36 & sim.Oracle: idempotent match
			// MUST NOT mutate Pending.
			return hdr.PendingCount > 0, statev2.ErrIdempotentResponse
		}
		return false, statev2.ErrDuplicateResponse
	}

	// Read step input length BEFORE mutating so any corruption error leaves the run untouched.
	deltaSize := int64(len(data))
	if hdr.StepInputsHandle != InvalidHandle {
		prevInLen, hadInput, err := lookupStepInputLen(e.alloc, hdr.StepInputsHandle, stepID, hint)
		if err != nil {
			return false, err
		}
		if hadInput {
			deltaSize -= int64(prevInLen)
		}
	}
	nextStateSize := int64(hdr.StateSize) + deltaSize
	if nextStateSize < 0 {
		nextStateSize = 0
	} else if nextStateSize > math.MaxUint32 {
		return false, ErrChunkTooLarge
	}

	// Pre-validate/decode Pending BEFORE staging or mutating the run so a
	// corrupt pending blob returns ErrCorruptFrame with zero partial writes.
	var (
		hasPendingRemoval  bool
		nextPendingEncoded []byte
		nextPendingCount   int
	)
	if hdr.PendingCount > 0 {
		pendingIDs, err := e.readPendingLocked(headChunk, &hdr, hint)
		if err != nil {
			return false, err
		}
		for i, p := range pendingIDs {
			if p == stepID {
				hasPendingRemoval = true
				next := append(pendingIDs[:i], pendingIDs[i+1:]...)
				if len(next) > 0 {
					nextPendingEncoded, nextPendingCount, err = encodePendingSet(next)
					if err != nil {
						return false, err
					}
				}
				break
			}
		}
	}

	if err := e.appendStepAndStackLocked(headChunk, &hdr, stepID, data, hint); err != nil {
		return false, err
	}
	if hasPendingRemoval {
		if err := e.applyPendingEncodedLocked(headChunk, &hdr, nextPendingEncoded, nextPendingCount, hint); err != nil {
			hdr.encode(headChunk)
			e.syncIndexEntry(&hdr, ent, nowSec)
			return false, err
		}
	}

	hdr.StateSize = uint32(nextStateSize)
	hdr.StepCount++
	if mdDelta := state.MetadataSizeDeltaFromContext(ctx); mdDelta > 0 {
		hdr.MetadataSize += int64(mdDelta)
	}
	hdr.encode(headChunk)

	ent.StateSize = hdr.StateSize
	ent.StepCount = satUint16(hdr.StepCount)
	ent.MetadataSize = clampUint32Cache(hdr.MetadataSize)
	ent.PendingCount = satUint8(uint32(hdr.PendingCount))
	bumpGeneration(ent)
	ent.LastTouchSec = nowSec
	return hdr.PendingCount > 0, nil
}

func (e *Engine) SavePending(_ context.Context, id statev2.ID, pending []string) error {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	encoded, count, err := encodePendingSet(pending)
	if err != nil {
		return err
	}

	nowSec := e.nowSec()
	sp, bi, ok := e.index.tryLockSprig(id.RunID)
	if !ok {
		return ErrEngineClosed
	}
	defer sp.mu.Unlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return nil
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return err
	}

	if count == 0 {
		freeChunkChain(e.alloc, hdr.PendingHandle, hint)
		hdr.PendingHandle = InvalidHandle
		hdr.InlinePendingLen = 0
		hdr.PendingCount = 0
	} else if avail := len(headChunk) - hdr.inlineStepsEnd(); len(encoded) <= avail {
		// Store Pending inline at the tail of HeadChunk with zero slab allocations.
		copy(headChunk[len(headChunk)-len(encoded):], encoded)
		freeChunkChain(e.alloc, hdr.PendingHandle, hint)
		hdr.PendingHandle = InvalidHandle
		hdr.InlinePendingLen = uint16(len(encoded))
		hdr.PendingCount = uint16(count)
	} else {
		newH, err := writeBlobChain(e.alloc, encoded, hint)
		if err != nil {
			return err
		}
		freeChunkChain(e.alloc, hdr.PendingHandle, hint)
		hdr.PendingHandle = newH
		hdr.InlinePendingLen = 0
		hdr.PendingCount = uint16(count)
	}
	hdr.encode(headChunk)

	ent.PendingCount = satUint8(uint32(count))
	bumpGeneration(ent)
	ent.LastTouchSec = nowSec
	return nil
}

func (e *Engine) ConsumePause(ctx context.Context, p state.Pause, opts state.ConsumePauseOpts) (state.ConsumePauseResult, error) {
	id := statev2.IDFromPause(p)
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return state.ConsumePauseResult{}, ErrEngineClosed
	}
	if p.DataKey == "" {
		return state.ConsumePauseResult{DidConsume: true}, nil
	}
	var raw []byte
	if b, ok := opts.Data.([]byte); ok && json.Valid(b) {
		raw = b
	} else {
		var err error
		raw, err = json.Marshal(opts.Data)
		if err != nil {
			return state.ConsumePauseResult{}, fmt.Errorf("engine: marshal pause data: %w", err)
		}
	}
	hasPending, err := e.saveStepLocked(ctx, id, p.DataKey, raw, hint)
	switch {
	case err == nil:
		return state.ConsumePauseResult{DidConsume: true, HasPendingSteps: hasPending}, nil
	case errors.Is(err, statev2.ErrIdempotentResponse):
		return state.ConsumePauseResult{DidConsume: true, HasPendingSteps: hasPending}, nil
	case errors.Is(err, statev2.ErrDuplicateResponse):
		return state.ConsumePauseResult{DidConsume: false, HasPendingSteps: false}, nil
	default:
		return state.ConsumePauseResult{}, err
	}
}

// Migrate atomically installs or replaces a run's full state snapshot.
//
// Intentional differences from legacy multi-key Redis:
//   - Replaces the run's full state atomically (including InboxWaits.Answered)
//     rather than merging into existing Redis keys.
//   - When overwriting a live run with a changed Config.Idempotency key,
//     preserves the old key(s) in MetaAux.PrevIdemKeys without removing them
//     from idemStore so both live dedup and subsequent Delete tombstoning work.
func (e *Engine) Migrate(_ context.Context, s statev2.MigrateState) error {
	var (
		oldHandle SlabHandle
		oldGen    uint32
		hasHook   bool
	)

	id := s.Metadata.ID
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	if e.closed.Load() {
		e.lifecycleMu.RUnlock(hint)
		return ErrEngineClosed
	}
	hasHook = e.reclaimHook != nil
	nowMS := e.nowMS()
	nowSec := uint32(max(nowMS/1000, 0))

	evts, normEventSize, err := normalizeEvents(s.Events)
	if err != nil {
		e.lifecycleMu.RUnlock(hint)
		return fmt.Errorf("engine: normalize migrate events: %w", err)
	}
	if uint64(normEventSize) > math.MaxUint32 {
		e.lifecycleMu.RUnlock(hint)
		return ErrChunkTooLarge
	}
	encodedEvents, err := encodeEvents(evts)
	if err != nil {
		e.lifecycleMu.RUnlock(hint)
		return err
	}
	var encodedStepInputs []byte
	if len(s.StepInputs) > 0 {
		encodedStepInputs, err = encodeStepInputs(s.StepInputs)
		if err != nil {
			e.lifecycleMu.RUnlock(hint)
			return err
		}
	}
	var encodedPending []byte
	var pendingCount int
	if len(s.PendingSteps) > 0 {
		encodedPending, pendingCount, err = encodePendingSet(s.PendingSteps)
		if err != nil {
			e.lifecycleMu.RUnlock(hint)
			return err
		}
	}

	// Preserve non-zero migrated metrics, falling back to computed values only
	// when zero and data is non-empty (matching sim.Oracle.Migrate).
	computedStateSize := int64(normEventSize)
	for k, v := range s.StepInputs {
		if _, hasOut := s.Steps[k]; !hasOut {
			computedStateSize += int64(len(v))
		}
	}
	for _, v := range s.Steps {
		computedStateSize += int64(len(v))
	}

	eventSize := int64(s.Metadata.Metrics.EventSize)
	if eventSize == 0 && len(evts) > 0 {
		eventSize = int64(normEventSize)
	}
	stepCount := int64(s.Metadata.Metrics.StepCount)
	if stepCount == 0 && len(s.Steps) > 0 {
		stepCount = int64(len(s.Steps))
	}
	stateSize := int64(s.Metadata.Metrics.StateSize)
	if stateSize == 0 && (len(evts) > 0 || len(s.Steps) > 0 || len(s.StepInputs) > 0) {
		stateSize = computedStateSize
	}
	if eventSize < 0 || eventSize > math.MaxUint32 ||
		stepCount < 0 || stepCount > math.MaxUint32 ||
		stateSize < 0 || stateSize > math.MaxUint32 {
		e.lifecycleMu.RUnlock(hint)
		return fmt.Errorf("engine: migrate metrics out of uint32 bounds")
	}

	// Peek any existing live run's idempotency keys so overwriting with a
	// changed key preserves all prior keys for subsequent Delete tombstoning.
	var prevIdemKeys []string
	if sp, bi, ok := e.index.tryRLockSprig(id.RunID); ok {
		if _, ent, found := sp.findLocked(bi, id.RunID); found && ent.IsLive() {
			if _, _, oldKey, oldPrev, _, peekErr := e.extractIdemInfoForEntryLocked(ent, id, hint); peekErr == nil {
				prevIdemKeys = mergePrevIdemKeys(oldKey, oldPrev, s.Metadata.Config.Idempotency)
			}
		}
		sp.mu.RUnlock()
	}

	for {
		metaAux, err := encodeMetaAux(&s.Metadata.Config, prevIdemKeys)
		if err != nil {
			e.lifecycleMu.RUnlock(hint)
			return err
		}

		// Build new off-heap chunks before swapping under the sprig lock so
		// idempotent/failed Migrate leaves existing state untouched and leaks 0 chunks.
		headH, headChunk, err := e.alloc.AllocClassHint(0, hint)
		if err != nil {
			e.lifecycleMu.RUnlock(hint)
			return err
		}
		hdr := hotRunHeader{
			Flags:           hdrFlagMigrated,
			RunID:           id.RunID,
			FunctionID:      id.FunctionID,
			AppID:           id.Tenant.AppID,
			EnvID:           id.Tenant.EnvID,
			AccountID:       id.Tenant.AccountID,
			FunctionVersion: int64(s.Metadata.Config.FunctionVersion),
			RequestVersion:  int64(s.Metadata.Config.RequestVersion),
			MetadataSize:    int64(s.Metadata.Metrics.MetadataSize),
			EventSize:       uint32(eventSize),
			StateSize:       uint32(stateSize),
			StepCount:       uint32(stepCount),
		}
		if s.Metadata.Config.HasAI {
			hdr.Flags |= hdrFlagHasAI
		}
		if s.Metadata.Config.ForceStepPlan {
			hdr.Flags |= hdrFlagForceStepPlan
		}
		if !s.Metadata.Config.StartedAt.IsZero() {
			hdr.StartedAtMS = s.Metadata.Config.StartedAt.UnixMilli()
			hdr.Flags |= hdrFlagStartedAtSet
		}
		if !s.Metadata.Config.ScheduledAt.IsZero() {
			hdr.ScheduledAtMS = s.Metadata.Config.ScheduledAt.UnixMilli()
			hdr.Flags |= hdrFlagScheduledAtSet
		}

		abortBuild := func(err error) error {
			hdr.encode(headChunk)
			freeRunChunks(e.alloc, headH, hint)
			e.lifecycleMu.RUnlock(hint)
			return err
		}

		inlineOff := hotRunHeaderSize
		if len(metaAux) > 0 {
			if len(metaAux) <= headChunkInlineCap {
				copy(headChunk[inlineOff:inlineOff+len(metaAux)], metaAux)
				hdr.InlineMetaAuxLen = uint16(len(metaAux))
				inlineOff += len(metaAux)
			} else {
				mh, err := writeBlobChain(e.alloc, metaAux, hint)
				if err != nil {
					return abortBuild(err)
				}
				hdr.MetaAuxHandle = mh
			}
		}
		if len(encodedEvents) > 0 {
			remInline := (4 << 10) - inlineOff
			if len(encodedEvents) <= remInline {
				copy(headChunk[inlineOff:inlineOff+len(encodedEvents)], encodedEvents)
				hdr.InlineEventsLen = uint16(len(encodedEvents))
			} else {
				eh, err := writeBlobChain(e.alloc, encodedEvents, hint)
				if err != nil {
					return abortBuild(err)
				}
				hdr.EventsHandle = eh
			}
		}

		if len(encodedStepInputs) > 0 {
			sih, err := writeBlobChain(e.alloc, encodedStepInputs, hint)
			if err != nil {
				return abortBuild(err)
			}
			hdr.StepInputsHandle = sih
		}

		// Pack steps inline inside HeadChunk when s.Steps and s.Stack are a clean
		// 1:1 unique match fitting within HeadChunk; otherwise store externally to
		// preserve arbitrary mismatched Stack/Steps layouts verbatim.
		canInlineSteps := len(s.Steps) > 0 && len(s.Steps) == len(s.Stack) && len(s.Steps) <= inlineMaxSteps
		if canInlineSteps {
			seen := make(map[string]struct{}, len(s.Stack))
			totalFrames := 0
			avail := len(headChunk) - hdr.inlineStepsEnd()
			for _, sid := range s.Stack {
				raw, ok := s.Steps[sid]
				if !ok || len(sid) > math.MaxUint16 {
					canInlineSteps = false
					break
				}
				if _, dup := seen[sid]; dup {
					canInlineSteps = false
					break
				}
				seen[sid] = struct{}{}
				fLen := stepFrameSize(sid, raw)
				if totalFrames+fLen > avail {
					canInlineSteps = false
					break
				}
				totalFrames += fLen
			}
		}

		if canInlineSteps {
			for _, sid := range s.Stack {
				fitted, err := appendInlineStep(headChunk, &hdr, sid, s.Steps[sid])
				if err != nil {
					return abortBuild(err)
				}
				if !fitted {
					return abortBuild(ErrCorruptFrame)
				}
			}
		} else {
			// Preserve exact Stack order while storing all steps in binary framing,
			// setting stepDirEntry.StackIndex to the actual index in s.Stack.
			if len(s.Steps) > 0 {
				dirH, dirCap, _, _, err := prepareStepDirCapacity(e.alloc, &hdr, len(s.Steps), hint)
				if err != nil {
					return abortBuild(err)
				}
				hdr.StepDirHandle = dirH
				hdr.StepDirCap = dirCap

				written := make(map[string]struct{}, len(s.Steps))
				for stackIdx, sid := range s.Stack {
					raw, ok := s.Steps[sid]
					if !ok {
						continue
					}
					if _, dup := written[sid]; dup {
						continue
					}
					written[sid] = struct{}{}
					sh, off, fLen, err := appendFramedStep(e.alloc, &hdr, sid, raw, hint)
					if err != nil {
						return abortBuild(err)
					}
					var sFlags uint32
					if maybeInboxPayload(raw) {
						sFlags |= stepDirFlagMaybeInbox
					}
					if _, err := stepDirInsertInto(e.alloc, hdr.StepDirHandle, hdr.StepDirCap, stepDirEntry{
						Hash:       stepIDHash(sid),
						Handle:     sh,
						Offset:     off,
						FrameLen:   fLen,
						StackIndex: uint32(stackIdx),
						Flags:      sFlags,
					}, hint); err != nil {
						return abortBuild(err)
					}
					hdr.StepDirCount++
				}
				// Any step not listed in Stack (deterministic sorted order).
				if len(written) < len(s.Steps) {
					extra := make([]string, 0, len(s.Steps)-len(written))
					for sid := range s.Steps {
						if _, ok := written[sid]; !ok {
							extra = append(extra, sid)
						}
					}
					sort.Strings(extra)
					for _, sid := range extra {
						raw := s.Steps[sid]
						sh, off, fLen, err := appendFramedStep(e.alloc, &hdr, sid, raw, hint)
						if err != nil {
							return abortBuild(err)
						}
						var sFlags uint32
						if maybeInboxPayload(raw) {
							sFlags |= stepDirFlagMaybeInbox
						}
						if _, err := stepDirInsertInto(e.alloc, hdr.StepDirHandle, hdr.StepDirCap, stepDirEntry{
							Hash:       stepIDHash(sid),
							Handle:     sh,
							Offset:     off,
							FrameLen:   fLen,
							StackIndex: math.MaxUint32,
							Flags:      sFlags,
						}, hint); err != nil {
							return abortBuild(err)
						}
						hdr.StepDirCount++
					}
				}
			}
			for _, sid := range s.Stack {
				if err := appendStackID(e.alloc, &hdr, sid, hint); err != nil {
					return abortBuild(err)
				}
			}
		}

		if len(encodedPending) > 0 {
			if avail := len(headChunk) - hdr.inlineStepsEnd(); len(encodedPending) <= avail {
				copy(headChunk[len(headChunk)-len(encodedPending):], encodedPending)
				hdr.InlinePendingLen = uint16(len(encodedPending))
				hdr.PendingCount = uint16(pendingCount)
			} else {
				ph, err := writeBlobChain(e.alloc, encodedPending, hint)
				if err != nil {
					return abortBuild(err)
				}
				hdr.PendingHandle = ph
				hdr.PendingCount = uint16(pendingCount)
			}
		}

		if len(s.Defers) > 0 {
			keys := make([]string, 0, len(s.Defers))
			for k := range s.Defers {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			stored := make([]storedDefer, 0, len(keys))
			var agg uint64
			for _, k := range keys {
				d := s.Defers[k]
				var inH SlabHandle
				if len(d.Input) > 0 {
					var err error
					inH, err = writeBlobChain(e.alloc, d.Input, hint)
					if err != nil {
						for _, prev := range stored {
							freeChunkChain(e.alloc, prev.InputHandle, hint)
						}
						return abortBuild(err)
					}
				}
				agg += uint64(len(d.Input))
				if agg > math.MaxUint32 {
					freeChunkChain(e.alloc, inH, hint)
					for _, prev := range stored {
						freeChunkChain(e.alloc, prev.InputHandle, hint)
					}
					return abortBuild(ErrChunkTooLarge)
				}
				var metaCopy json.RawMessage
				hasMeta := len(d.Meta) > 0
				if hasMeta {
					metaCopy = append([]byte(nil), d.Meta...)
				}
				hashedID := d.HashedID
				if hashedID == "" {
					hashedID = k
				}
				stored = append(stored, storedDefer{
					FnSlug:         d.FnSlug,
					HashedID:       hashedID,
					ScheduleStatus: d.ScheduleStatus,
					InputLen:       uint32(len(d.Input)),
					InputHandle:    inH,
					HasMeta:        hasMeta,
					Meta:           metaCopy,
				})
			}
			encDefers, err := encodeStoredDefers(stored)
			if err != nil {
				for _, prev := range stored {
					freeChunkChain(e.alloc, prev.InputHandle, hint)
				}
				return abortBuild(err)
			}
			dh, err := writeBlobChain(e.alloc, encDefers, hint)
			if err != nil {
				for _, prev := range stored {
					freeChunkChain(e.alloc, prev.InputHandle, hint)
				}
				return abortBuild(err)
			}
			hdr.DefersHandle = dh
			hdr.DeferCount = uint16(len(stored))
			hdr.DeferAggBytes = uint32(agg)
		}

		if len(s.InboxWaits.Waits) > 0 || len(s.InboxWaits.Closed) > 0 || len(s.InboxWaits.Answered) > 0 {
			ist := newStoredInboxState()
			for _, w := range s.InboxWaits.Waits {
				ist.Waits[w.Inbox] = cloneInboxWait(w)
			}
			for _, inbox := range s.InboxWaits.Closed {
				ist.Closed[inbox] = "1"
			}
			for _, a := range s.InboxWaits.Answered {
				ist.Answered[inboxAnswerKey(a.Inbox, a.WaitID)] = a
			}
			encInbox, err := encodeInboxState(ist)
			if err != nil {
				return abortBuild(err)
			}
			ih, err := writeBlobChain(e.alloc, encInbox, hint)
			if err != nil {
				return abortBuild(err)
			}
			hdr.InboxHandle = ih
		}

		hdr.encode(headChunk)

		sp, bi, ok := e.index.tryLockSprig(id.RunID)
		if !ok {
			return abortBuild(ErrEngineClosed)
		}
		if slot, ent, found := sp.findLocked(bi, id.RunID); found {
			if ent.IsLive() {
				// Re-verify prior idempotency keys under the sprig write lock in
				// case a concurrent Migrate or Create changed the live run.
				if _, _, curKey, curPrev, _, err := e.extractIdemInfoForEntryLocked(ent, id, hint); err == nil {
					curMerged := mergePrevIdemKeys(curKey, curPrev, s.Metadata.Config.Idempotency)
					if !stringSlicesEqual(curMerged, prevIdemKeys) {
						sp.mu.Unlock()
						freeRunChunks(e.alloc, headH, hint)
						prevIdemKeys = curMerged
						continue
					}
				}
				oldHandle = SlabHandle(ent.HotHandle)
			} else if ent.TierState == TierTombstone {
				sp.unlinkTombstoneLocked(slot)
				sp.liveCount.Store(sp.liveCount.Load() + 1)
			}
			ent.HotHandle = uint64(headH)
			ent.ColdLoc = 0
			bumpGeneration(ent)
			oldGen = ent.Generation
			ent.StateSize = hdr.StateSize
			ent.LastTouchSec = nowSec
			ent.MetadataSize = clampUint32Cache(hdr.MetadataSize)
			ent.StepCount = satUint16(hdr.StepCount)
			ent.ReqVersion = clampInt16Cache(hdr.RequestVersion)
			ent.TierState = TierHot
			ent.Flags = indexFlagsFromHeader(&hdr)
			ent.DeferCount = satUint8(uint32(hdr.DeferCount))
			ent.PendingCount = satUint8(uint32(hdr.PendingCount))
			ent.StartedAtDelta = startedAtDeltaSec(id.RunID, hdr.StartedAtMS, hdr.Flags&hdrFlagStartedAtSet != 0)
			sp.syncMeta[slot] = SlotSyncMeta{}
		} else {
			newSlot, err := sp.allocSlotLocked(nowSec, e.index.tombstoneTTLSec)
			if err != nil {
				sp.mu.Unlock()
				return abortBuild(err)
			}
			sp.insertNewLocked(bi, newSlot, RunIndexEntry{
				RunID:          id.RunID,
				HotHandle:      uint64(headH),
				Generation:     1,
				StateSize:      hdr.StateSize,
				LastTouchSec:   nowSec,
				MetadataSize:   clampUint32Cache(hdr.MetadataSize),
				StepCount:      satUint16(hdr.StepCount),
				ReqVersion:     clampInt16Cache(hdr.RequestVersion),
				TierState:      TierHot,
				Flags:          indexFlagsFromHeader(&hdr),
				DeferCount:     satUint8(uint32(hdr.DeferCount)),
				PendingCount:   satUint8(uint32(hdr.PendingCount)),
				StartedAtDelta: startedAtDeltaSec(id.RunID, hdr.StartedAtMS, hdr.Flags&hdrFlagStartedAtSet != 0),
			})
			sp.liveCount.Store(sp.liveCount.Load() + 1)
		}
		sp.mu.Unlock()
		break
	}

	// If Migrate explicitly revived a previously deleted RunID, clear any stale
	// 24h deleted-run marker so subsequent Create/Exists observe the live run.
	dk := deletedRunIdemKey(id.RunID)
	dst := e.idem.stripeForKey(dk)
	dst.mu.Lock()
	dst.deleteLocked(dk)
	dst.mu.Unlock()

	// Preserve any pre-existing idemStore entry when Migrate overwrites a live
	// run (matching Redis v2_adapter.go & sim.Oracle: Create(r1,"K") ->
	// Migrate(r1,"K2") -> Create(r2,"K") still returns ErrIdentifierExists).
	if oldHandle != InvalidHandle && !hasHook {
		freeRunChunks(e.alloc, oldHandle, hint)
	}
	e.lifecycleMu.RUnlock(hint)

	if oldHandle != InvalidHandle && hasHook {
		e.invokeReclaimHook(id.RunID, oldGen, oldHandle)
	}
	return nil
}

// --- StateLoader ---

func (e *Engine) LoadMetadata(_ context.Context, id statev2.ID, opts ...statev2.LoadMetadataOption) (statev2.Metadata, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return statev2.Metadata{}, ErrEngineClosed
	}
	lopts := statev2.ApplyLoadMetadataOpts(opts)
	sp, bi, ok := e.index.tryRLockSprig(id.RunID)
	if !ok {
		return statev2.Metadata{}, ErrEngineClosed
	}
	defer sp.mu.RUnlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return statev2.Metadata{}, statev2.ErrRunNotFound
	}
	headH, _, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return statev2.Metadata{}, err
	}
	return e.loadMetadataLocked(headH, lopts.OmitStackAndStepMetrics, hint)
}

func (e *Engine) LoadEvents(_ context.Context, id statev2.ID) ([]json.RawMessage, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	sp, bi, ok := e.index.tryRLockSprig(id.RunID)
	if !ok {
		return nil, ErrEngineClosed
	}
	defer sp.mu.RUnlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return nil, state.ErrEventNotFound
	}
	headH, _, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return nil, err
	}
	return e.loadEventsLocked(headH, hint)
}

func (e *Engine) LoadSteps(_ context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	sp, bi, ok := e.index.tryRLockSprig(id.RunID)
	if !ok {
		return nil, ErrEngineClosed
	}
	defer sp.mu.RUnlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return map[string]json.RawMessage{}, nil
	}
	headH, _, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return nil, err
	}
	return e.loadMergedStepsLocked(headH, hint)
}

func (e *Engine) LoadStepInputs(_ context.Context, id statev2.ID) (map[string]json.RawMessage, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	sp, bi, ok := e.index.tryRLockSprig(id.RunID)
	if !ok {
		return nil, ErrEngineClosed
	}
	defer sp.mu.RUnlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return map[string]json.RawMessage{}, nil
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}
	if hdr.StepInputsHandle == InvalidHandle {
		return map[string]json.RawMessage{}, nil
	}
	buf, err := readBlobChain(e.alloc, hdr.StepInputsHandle, hint)
	if err != nil {
		return nil, err
	}
	return decodeStepInputs(buf)
}

func (e *Engine) LoadStepsWithIDs(_ context.Context, id statev2.ID, stepIDs []string) (map[string]json.RawMessage, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	out := make(map[string]json.RawMessage)
	if len(stepIDs) == 0 {
		return out, nil
	}
	sp, bi, ok := e.index.tryRLockSprig(id.RunID)
	if !ok {
		return nil, ErrEngineClosed
	}
	defer sp.mu.RUnlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return out, nil
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}
	for _, sid := range stepIDs {
		data, exists, err := e.lookupStepDataLocked(headChunk, &hdr, sid, hint)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		cp := make([]byte, len(data))
		copy(cp, data)
		out[sid] = cp
	}
	return out, nil
}

func (e *Engine) LoadStack(_ context.Context, id statev2.ID) ([]string, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	sp, bi, ok := e.index.tryRLockSprig(id.RunID)
	if !ok {
		return nil, ErrEngineClosed
	}
	defer sp.mu.RUnlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return []string{}, nil
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}
	return e.readStackFromHeadLocked(headChunk, &hdr, hint)
}

func (e *Engine) LoadPending(_ context.Context, id statev2.ID) ([]string, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	sp, bi, ok := e.index.tryRLockSprig(id.RunID)
	if !ok {
		return nil, ErrEngineClosed
	}
	defer sp.mu.RUnlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return []string{}, nil
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}
	return e.readPendingLocked(headChunk, &hdr, hint)
}

func (e *Engine) LoadState(_ context.Context, id statev2.ID) (statev2.State, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return statev2.State{}, ErrEngineClosed
	}
	sp, bi, ok := e.index.tryRLockSprig(id.RunID)
	if !ok {
		return statev2.State{}, ErrEngineClosed
	}
	defer sp.mu.RUnlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return statev2.State{}, statev2.ErrRunNotFound
	}
	return e.buildStateForEntryLocked(ent, hint)
}

// --- Defers ---
// SaveDefer, SetDeferStatus, and SaveRejectedDefer intentionally return
// statev2.ErrRunNotFound on missing/deleted runs rather than materializing
// orphan keys as legacy multi-key Redis does.

func (e *Engine) SaveDefer(_ context.Context, id statev2.ID, d statev2.Defer) error {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	nowSec := e.nowSec()
	sp, bi, ok := e.index.tryLockSprig(id.RunID)
	if !ok {
		return ErrEngineClosed
	}
	defer sp.mu.Unlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return statev2.ErrRunNotFound
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return err
	}

	var defers []storedDefer
	if hdr.DefersHandle != InvalidHandle {
		buf, err := readBlobChain(e.alloc, hdr.DefersHandle, hint)
		if err != nil {
			return err
		}
		defers, err = decodeStoredDefers(buf)
		if err != nil {
			return err
		}
	}

	// Dup check FIRST (before count or aggregate caps).
	for i := range defers {
		if defers[i].HashedID == d.HashedID {
			return nil
		}
	}
	if len(defers) >= consts.MaxDefersPerRun {
		return statev2.ErrDeferLimitExceeded
	}

	if len(d.Input) > 0 && int(hdr.DeferAggBytes)+len(d.Input) > consts.MaxDeferInputAggregateSize {
		// Persist a Rejected sentinel consuming 1 count slot, 0 input bytes, nil Meta.
		defers = append(defers, storedDefer{
			FnSlug:         d.FnSlug,
			HashedID:       d.HashedID,
			ScheduleStatus: enums.DeferStatusRejected,
		})
		enc, err := encodeStoredDefers(defers)
		if err != nil {
			return err
		}
		newH, err := writeBlobChain(e.alloc, enc, hint)
		if err != nil {
			return err
		}
		freeChunkChain(e.alloc, hdr.DefersHandle, hint)
		hdr.DefersHandle = newH
		hdr.DeferCount = uint16(len(defers))
		hdr.encode(headChunk)
		ent.DeferCount = satUint8(uint32(hdr.DeferCount))
		ent.Flags = indexFlagsFromHeader(&hdr)
		bumpGeneration(ent)
		ent.LastTouchSec = nowSec
		return statev2.ErrDeferInputAggregateExceeded
	}

	var inH SlabHandle
	if len(d.Input) > 0 {
		inH, err = writeBlobChain(e.alloc, d.Input, hint)
		if err != nil {
			return err
		}
	}
	var metaCopy json.RawMessage
	hasMeta := len(d.Meta) > 0
	if hasMeta {
		metaCopy = append([]byte(nil), d.Meta...)
	}
	defers = append(defers, storedDefer{
		FnSlug:         d.FnSlug,
		HashedID:       d.HashedID,
		ScheduleStatus: d.ScheduleStatus,
		InputLen:       uint32(len(d.Input)),
		InputHandle:    inH,
		HasMeta:        hasMeta,
		Meta:           metaCopy,
	})
	enc, err := encodeStoredDefers(defers)
	if err != nil {
		freeChunkChain(e.alloc, inH, hint)
		return err
	}
	newH, err := writeBlobChain(e.alloc, enc, hint)
	if err != nil {
		freeChunkChain(e.alloc, inH, hint)
		return err
	}
	freeChunkChain(e.alloc, hdr.DefersHandle, hint)
	hdr.DefersHandle = newH
	hdr.DeferCount = uint16(len(defers))
	if len(d.Input) > 0 {
		hdr.DeferAggBytes += uint32(len(d.Input))
	}
	hdr.encode(headChunk)

	ent.DeferCount = satUint8(uint32(hdr.DeferCount))
	ent.Flags = indexFlagsFromHeader(&hdr)
	bumpGeneration(ent)
	ent.LastTouchSec = nowSec
	return nil
}

func (e *Engine) SetDeferStatus(_ context.Context, id statev2.ID, hashedID string, status enums.DeferStatus) error {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	nowSec := e.nowSec()
	sp, bi, ok := e.index.tryLockSprig(id.RunID)
	if !ok {
		return ErrEngineClosed
	}
	defer sp.mu.Unlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return statev2.ErrRunNotFound
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return err
	}

	var defers []storedDefer
	if hdr.DefersHandle != InvalidHandle {
		buf, err := readBlobChain(e.alloc, hdr.DefersHandle, hint)
		if err != nil {
			return err
		}
		defers, err = decodeStoredDefers(buf)
		if err != nil {
			return err
		}
	}

	foundIdx := -1
	for i := range defers {
		if defers[i].HashedID == hashedID {
			foundIdx = i
			break
		}
	}
	if foundIdx < 0 {
		return fmt.Errorf("defer not found for hashedID %q", hashedID)
	}

	d := &defers[foundIdx]
	d.ScheduleStatus = status

	var freedInput SlabHandle
	var freedInputLen uint32
	if status == enums.DeferStatusAborted {
		freedInputLen = d.InputLen
		freedInput = d.InputHandle
		d.InputHandle = InvalidHandle
		d.InputLen = 0
	}

	enc, err := encodeStoredDefers(defers)
	if err != nil {
		return err
	}
	newH, err := writeBlobChain(e.alloc, enc, hint)
	if err != nil {
		return err
	}
	freeChunkChain(e.alloc, hdr.DefersHandle, hint)
	freeChunkChain(e.alloc, freedInput, hint)
	if freedInputLen > 0 {
		if hdr.DeferAggBytes >= freedInputLen {
			hdr.DeferAggBytes -= freedInputLen
		} else {
			hdr.DeferAggBytes = 0
		}
	}
	hdr.DefersHandle = newH
	hdr.encode(headChunk)

	bumpGeneration(ent)
	ent.LastTouchSec = nowSec
	return nil
}

func (e *Engine) SaveRejectedDefer(_ context.Context, id statev2.ID, fnSlug string, hashedID string) error {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	nowSec := e.nowSec()
	sp, bi, ok := e.index.tryLockSprig(id.RunID)
	if !ok {
		return ErrEngineClosed
	}
	defer sp.mu.Unlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return statev2.ErrRunNotFound
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return err
	}

	var defers []storedDefer
	if hdr.DefersHandle != InvalidHandle {
		buf, err := readBlobChain(e.alloc, hdr.DefersHandle, hint)
		if err != nil {
			return err
		}
		defers, err = decodeStoredDefers(buf)
		if err != nil {
			return err
		}
	}
	for i := range defers {
		if defers[i].HashedID == hashedID {
			return nil
		}
	}
	if len(defers) >= consts.MaxDefersPerRun {
		return statev2.ErrDeferLimitExceeded
	}
	defers = append(defers, storedDefer{
		FnSlug:         fnSlug,
		HashedID:       hashedID,
		ScheduleStatus: enums.DeferStatusRejected,
	})
	enc, err := encodeStoredDefers(defers)
	if err != nil {
		return err
	}
	newH, err := writeBlobChain(e.alloc, enc, hint)
	if err != nil {
		return err
	}
	freeChunkChain(e.alloc, hdr.DefersHandle, hint)
	hdr.DefersHandle = newH
	hdr.DeferCount = uint16(len(defers))
	hdr.encode(headChunk)

	ent.DeferCount = satUint8(uint32(hdr.DeferCount))
	ent.Flags = indexFlagsFromHeader(&hdr)
	bumpGeneration(ent)
	ent.LastTouchSec = nowSec
	return nil
}

func (e *Engine) LoadDefers(_ context.Context, id statev2.ID) (map[string]statev2.Defer, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	out := make(map[string]statev2.Defer)
	sp, bi, ok := e.index.tryRLockSprig(id.RunID)
	if !ok {
		return nil, ErrEngineClosed
	}
	defer sp.mu.RUnlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return out, nil
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}
	if hdr.DefersHandle == InvalidHandle {
		return out, nil
	}
	buf, err := readBlobChain(e.alloc, hdr.DefersHandle, hint)
	if err != nil {
		return nil, err
	}
	defers, err := decodeStoredDefers(buf)
	if err != nil {
		return nil, err
	}
	for _, sd := range defers {
		var input json.RawMessage
		if sd.InputHandle != InvalidHandle {
			inBytes, err := readBlobChain(e.alloc, sd.InputHandle, hint)
			if err != nil {
				return nil, err
			}
			if len(inBytes) > 0 {
				input = inBytes
			}
		}
		var meta json.RawMessage
		if sd.HasMeta && len(sd.Meta) > 0 {
			meta = append([]byte(nil), sd.Meta...)
		}
		out[sd.HashedID] = statev2.Defer{
			FnSlug:         sd.FnSlug,
			HashedID:       sd.HashedID,
			ScheduleStatus: sd.ScheduleStatus,
			Input:          input,
			Meta:           meta,
		}
	}
	return out, nil
}

func (e *Engine) LoadDefersMeta(_ context.Context, id statev2.ID) (map[string]statev2.DeferMeta, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	out := make(map[string]statev2.DeferMeta)
	sp, bi, ok := e.index.tryRLockSprig(id.RunID)
	if !ok {
		return nil, ErrEngineClosed
	}
	defer sp.mu.RUnlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return out, nil
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}
	if hdr.DefersHandle == InvalidHandle {
		return out, nil
	}
	buf, err := readBlobChain(e.alloc, hdr.DefersHandle, hint)
	if err != nil {
		return nil, err
	}
	defers, err := decodeStoredDefers(buf)
	if err != nil {
		return nil, err
	}
	for _, sd := range defers {
		var meta json.RawMessage
		if sd.HasMeta && len(sd.Meta) > 0 {
			meta = append([]byte(nil), sd.Meta...)
		}
		out[sd.HashedID] = statev2.DeferMeta{
			FnSlug:         sd.FnSlug,
			HashedID:       sd.HashedID,
			ScheduleStatus: sd.ScheduleStatus,
			Meta:           meta,
		}
	}
	return out, nil
}

// --- Inbox ---
// SaveInboxMessage, RecordInboxWait, and CloseInbox intentionally return
// statev2.ErrRunNotFound on missing/deleted runs rather than materializing
// orphan inbox keys as legacy multi-key Redis does.

func (e *Engine) SaveInboxMessage(_ context.Context, id statev2.ID, msg statev2.InboxMessage) (*statev2.InboxWake, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	nowSec := e.nowSec()
	sp, bi, ok := e.index.tryLockSprig(id.RunID)
	if !ok {
		return nil, ErrEngineClosed
	}
	defer sp.mu.Unlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return nil, statev2.ErrRunNotFound
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}

	ist, err := e.loadInboxLocked(&hdr, hint)
	if err != nil {
		return nil, err
	}
	if _, isClosed := ist.Closed[msg.Inbox]; isClosed {
		return nil, statev2.ErrInboxClosed
	}

	var (
		stagedMsg *stagedStepAppend
		addedMsg  bool
		msgLen    uint32
	)
	if existingData, exists, err := e.lookupStepDataLocked(headChunk, &hdr, msg.StepID, hint); err != nil {
		return nil, err
	} else if exists {
		if !bytes.Equal(existingData, msg.Value) {
			return nil, statev2.ErrDuplicateResponse
		}
		// Idempotent: write nothing, still evaluate wait below.
	} else {
		if msg.MaxSteps > 0 && int(hdr.StepCount) >= msg.MaxSteps {
			return nil, statev2.ErrInboxStepsFull
		}
		if msg.MaxStateSize > 0 && int(hdr.StateSize)+len(msg.Value) > msg.MaxStateSize {
			return nil, statev2.ErrInboxStateFull
		}
		if uint64(hdr.StateSize)+uint64(len(msg.Value)) > math.MaxUint32 {
			return nil, ErrChunkTooLarge
		}
		stagedMsg, err = e.stageStepAndStackLocked(headChunk, &hdr, msg.StepID, msg.Value, hint)
		if err != nil {
			return nil, err
		}
		addedMsg = true
		msgLen = uint32(len(msg.Value))
		hdr.StepCount++
		hdr.StateSize += msgLen
	}

	rollbackMsg := func() {
		if stagedMsg != nil {
			stagedMsg.rollback(e.alloc, &hdr, hint)
		}
		if addedMsg {
			hdr.StepCount--
			hdr.StateSize -= msgLen
		}
	}
	commitMsg := func() {
		if stagedMsg != nil {
			stagedMsg.commit(e.alloc, hint)
			stagedMsg = nil
		}
	}

	wait, hasWait := ist.Waits[msg.Inbox]
	if !hasWait {
		if addedMsg {
			commitMsg()
			hdr.encode(headChunk)
			e.syncIndexEntry(&hdr, ent, nowSec)
		}
		return nil, nil
	}

	if wait.Batch != nil {
		cut, err := e.inboxCutLocked(headChunk, &hdr, msg.Inbox, wait.Seen, wait.Batch.Max, hint)
		if err != nil {
			rollbackMsg()
			return nil, err
		}
		if cut == "" {
			if addedMsg {
				commitMsg()
				hdr.encode(headChunk)
				e.syncIndexEntry(&hdr, ent, nowSec)
			}
			return nil, nil
		}
		if err := e.saveInboxCutLocked(headChunk, &hdr, wait.ID, cut, hint); err != nil {
			rollbackMsg()
			return nil, err
		}
	} else {
		one := 1
		cut, err := e.inboxCutLocked(headChunk, &hdr, msg.Inbox, wait.Seen, &one, hint)
		if err != nil {
			rollbackMsg()
			return nil, err
		}
		if cut == "" {
			if addedMsg {
				commitMsg()
				hdr.encode(headChunk)
				e.syncIndexEntry(&hdr, ent, nowSec)
			}
			return nil, nil
		}
	}

	commitMsg()
	if err := e.removePendingLocked(headChunk, &hdr, wait.ID, hint); err != nil {
		hdr.encode(headChunk)
		e.syncIndexEntry(&hdr, ent, nowSec)
		return nil, err
	}
	hdr.encode(headChunk)
	e.syncIndexEntry(&hdr, ent, nowSec)
	return &statev2.InboxWake{
		Wait:        cloneInboxWait(wait),
		MessageStep: msg.StepID,
		HasPending:  hdr.PendingCount > 0,
	}, nil
}

func (e *Engine) RecordInboxWait(_ context.Context, id statev2.ID, wait statev2.InboxWait) (*statev2.InboxWake, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	nowSec := e.nowSec()
	sp, bi, ok := e.index.tryLockSprig(id.RunID)
	if !ok {
		return nil, ErrEngineClosed
	}
	defer sp.mu.Unlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return nil, statev2.ErrRunNotFound
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}

	ist, err := e.loadInboxLocked(&hdr, hint)
	if err != nil {
		return nil, err
	}

	if _, isClosed := ist.Closed[wait.Inbox]; isClosed {
		if err := e.removePendingLocked(headChunk, &hdr, wait.ID, hint); err != nil {
			return nil, err
		}
		hdr.encode(headChunk)
		e.syncIndexEntry(&hdr, ent, nowSec)
		return &statev2.InboxWake{
			Wait:       cloneInboxWait(wait),
			Closed:     true,
			HasPending: hdr.PendingCount > 0,
		}, nil
	}

	if wait.ParallelCoalesceKey != "" {
		inPend, err := e.isPendingLocked(headChunk, &hdr, wait.ID, hint)
		if err != nil {
			return nil, err
		}
		if !inPend {
			if wait.Batch != nil {
				saved, err := e.stepExistsLocked(headChunk, &hdr, wait.ID, hint)
				if err != nil {
					return nil, err
				}
				if saved {
					return &statev2.InboxWake{
						Wait:       cloneInboxWait(wait),
						HasPending: hdr.PendingCount > 0,
					}, nil
				}
			} else if ans, ok := ist.Answered[inboxAnswerKey(wait.Inbox, wait.ID)]; ok {
				return &statev2.InboxWake{
					Wait:        cloneInboxWait(wait),
					MessageStep: ans.MessageStep,
					HasPending:  hdr.PendingCount > 0,
				}, nil
			}
			return &statev2.InboxWake{
				Wait:  cloneInboxWait(wait),
				Ended: true,
			}, nil
		}
	}

	ist.Waits[wait.Inbox] = cloneInboxWait(wait)
	if wait.Batch != nil {
		cut, err := e.inboxCutLocked(headChunk, &hdr, wait.Inbox, wait.Seen, wait.Batch.Max, hint)
		if err != nil {
			return nil, err
		}
		if cut == "" && wait.Batch.Unread {
			cut, err = e.inboxCutLocked(headChunk, &hdr, wait.Inbox, "", nil, hint)
			if err != nil {
				return nil, err
			}
		}
		// Stage updated inbox blob BEFORE appending the batch cut step so OOM on
		// either allocation leaves hdr, headChunk, and existing slabs untouched.
		newInboxH, err := e.stageInboxLocked(ist, hint)
		if err != nil {
			return nil, err
		}
		if wait.Batch.Drain || wait.Batch.Unread || cut != "" {
			if err := e.saveInboxCutLocked(headChunk, &hdr, wait.ID, cut, hint); err != nil {
				freeChunkChain(e.alloc, newInboxH, hint)
				return nil, err
			}
			freeChunkChain(e.alloc, hdr.InboxHandle, hint)
			hdr.InboxHandle = newInboxH
			if err := e.removePendingLocked(headChunk, &hdr, wait.ID, hint); err != nil {
				hdr.encode(headChunk)
				e.syncIndexEntry(&hdr, ent, nowSec)
				return nil, err
			}
			hdr.encode(headChunk)
			e.syncIndexEntry(&hdr, ent, nowSec)
			return &statev2.InboxWake{
				Wait:       cloneInboxWait(wait),
				HasPending: hdr.PendingCount > 0,
			}, nil
		}
		freeChunkChain(e.alloc, hdr.InboxHandle, hint)
		hdr.InboxHandle = newInboxH
		hdr.encode(headChunk)
		e.syncIndexEntry(&hdr, ent, nowSec)
		return nil, nil
	}

	one := 1
	first, err := e.inboxCutLocked(headChunk, &hdr, wait.Inbox, wait.Seen, &one, hint)
	if err != nil {
		return nil, err
	}
	if first != "" {
		ist.Answered[inboxAnswerKey(wait.Inbox, wait.ID)] = statev2.InboxAnswer{
			Inbox:       wait.Inbox,
			WaitID:      wait.ID,
			MessageStep: first,
		}
		if err := e.saveInboxLocked(&hdr, ist, hint); err != nil {
			return nil, err
		}
		if err := e.removePendingLocked(headChunk, &hdr, wait.ID, hint); err != nil {
			hdr.encode(headChunk)
			e.syncIndexEntry(&hdr, ent, nowSec)
			return nil, err
		}
		hdr.encode(headChunk)
		e.syncIndexEntry(&hdr, ent, nowSec)
		return &statev2.InboxWake{
			Wait:        cloneInboxWait(wait),
			MessageStep: first,
			HasPending:  hdr.PendingCount > 0,
		}, nil
	}

	if err := e.saveInboxLocked(&hdr, ist, hint); err != nil {
		return nil, err
	}
	hdr.encode(headChunk)
	e.syncIndexEntry(&hdr, ent, nowSec)
	return nil, nil
}

func (e *Engine) TimeoutInboxWait(_ context.Context, id statev2.ID, inbox string, waitID string, data []byte) (*statev2.InboxWake, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	nowSec := e.nowSec()
	sp, bi, ok := e.index.tryLockSprig(id.RunID)
	if !ok {
		return nil, ErrEngineClosed
	}
	defer sp.mu.Unlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return nil, nil
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}
	ist, err := e.loadInboxLocked(&hdr, hint)
	if err != nil {
		return nil, err
	}
	wait, exists := ist.Waits[inbox]
	if !exists || wait.ID != waitID {
		return nil, nil
	}
	if saved, err := e.stepExistsLocked(headChunk, &hdr, waitID, hint); err != nil {
		return nil, err
	} else if !saved {
		if uint64(hdr.StateSize)+uint64(len(data)) > math.MaxUint32 {
			return nil, ErrChunkTooLarge
		}
		if err := e.appendStepAndStackLocked(headChunk, &hdr, waitID, data, hint); err != nil {
			return nil, err
		}
		hdr.StepCount++
		hdr.StateSize += uint32(len(data))
	}
	if err := e.removePendingLocked(headChunk, &hdr, waitID, hint); err != nil {
		hdr.encode(headChunk)
		e.syncIndexEntry(&hdr, ent, nowSec)
		return nil, err
	}
	hdr.encode(headChunk)
	e.syncIndexEntry(&hdr, ent, nowSec)
	return &statev2.InboxWake{
		Wait:       cloneInboxWait(wait),
		TimedOut:   true,
		HasPending: hdr.PendingCount > 0,
	}, nil
}

func (e *Engine) CloseInbox(_ context.Context, id statev2.ID, closing statev2.InboxClose) (*statev2.InboxWake, bool, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return nil, false, ErrEngineClosed
	}
	nowSec := e.nowSec()
	sp, bi, ok := e.index.tryLockSprig(id.RunID)
	if !ok {
		return nil, false, ErrEngineClosed
	}
	defer sp.mu.Unlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return nil, false, statev2.ErrRunNotFound
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return nil, false, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, false, err
	}
	ist, err := e.loadInboxLocked(&hdr, hint)
	if err != nil {
		return nil, false, err
	}

	saved, err := e.stepExistsLocked(headChunk, &hdr, closing.StepID, hint)
	if err != nil {
		return nil, false, err
	}
	var cut string
	if !saved {
		cut, err = e.inboxCutLocked(headChunk, &hdr, closing.Inbox, "", nil, hint)
		if err != nil {
			return nil, false, err
		}
	}

	// Stage updated inbox blob BEFORE appending the close step so OOM on either
	// allocation leaves hdr, headChunk, and RunIndexEntry untouched.
	ist.Closed[closing.Inbox] = closing.StepID
	newInboxH, err := e.stageInboxLocked(ist, hint)
	if err != nil {
		return nil, false, err
	}
	if !saved {
		if err := e.saveInboxCutLocked(headChunk, &hdr, closing.StepID, cut, hint); err != nil {
			freeChunkChain(e.alloc, newInboxH, hint)
			return nil, false, err
		}
	}
	freeChunkChain(e.alloc, hdr.InboxHandle, hint)
	hdr.InboxHandle = newInboxH

	if err := e.removePendingLocked(headChunk, &hdr, closing.StepID, hint); err != nil {
		hdr.encode(headChunk)
		e.syncIndexEntry(&hdr, ent, nowSec)
		return nil, false, err
	}

	if wait, hasWait := ist.Waits[closing.Inbox]; hasWait {
		if err := e.removePendingLocked(headChunk, &hdr, wait.ID, hint); err != nil {
			hdr.encode(headChunk)
			e.syncIndexEntry(&hdr, ent, nowSec)
			return nil, false, err
		}
		hdr.encode(headChunk)
		e.syncIndexEntry(&hdr, ent, nowSec)
		hp := hdr.PendingCount > 0
		return &statev2.InboxWake{
			Wait:       cloneInboxWait(wait),
			Closed:     true,
			HasPending: hp,
		}, hp, nil
	}

	hdr.encode(headChunk)
	e.syncIndexEntry(&hdr, ent, nowSec)
	return nil, hdr.PendingCount > 0, nil
}

func (e *Engine) DeleteInboxWait(_ context.Context, id statev2.ID, inbox string, waitID string) error {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return ErrEngineClosed
	}
	nowSec := e.nowSec()
	sp, bi, ok := e.index.tryLockSprig(id.RunID)
	if !ok {
		return ErrEngineClosed
	}
	defer sp.mu.Unlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return nil
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return err
	}
	if hdr.InboxHandle == InvalidHandle {
		return nil
	}
	ist, err := e.loadInboxLocked(&hdr, hint)
	if err != nil {
		return err
	}
	delete(ist.Answered, inboxAnswerKey(inbox, waitID))
	if wait, exists := ist.Waits[inbox]; exists && wait.ID == waitID {
		delete(ist.Waits, inbox)
	}
	if err := e.saveInboxLocked(&hdr, ist, hint); err != nil {
		return err
	}
	hdr.encode(headChunk)
	e.syncIndexEntry(&hdr, ent, nowSec)
	return nil
}

func (e *Engine) LoadInboxWaits(_ context.Context, id statev2.ID) (statev2.InboxWaitSet, error) {
	hint := uint32(e.index.SprigFor(id.RunID))
	e.lifecycleMu.RLock(hint)
	defer e.lifecycleMu.RUnlock(hint)
	if e.closed.Load() {
		return statev2.InboxWaitSet{}, ErrEngineClosed
	}
	sp, bi, ok := e.index.tryRLockSprig(id.RunID)
	if !ok {
		return statev2.InboxWaitSet{}, ErrEngineClosed
	}
	defer sp.mu.RUnlock()

	_, ent, found := sp.findLocked(bi, id.RunID)
	if !found || !ent.IsLive() {
		return statev2.InboxWaitSet{}, nil
	}
	_, headChunk, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return statev2.InboxWaitSet{}, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return statev2.InboxWaitSet{}, err
	}
	if hdr.InboxHandle == InvalidHandle {
		return statev2.InboxWaitSet{}, nil
	}
	ist, err := e.loadInboxLocked(&hdr, hint)
	if err != nil {
		return statev2.InboxWaitSet{}, err
	}

	var waits []statev2.InboxWait
	if len(ist.Waits) > 0 {
		waits = make([]statev2.InboxWait, 0, len(ist.Waits))
		for _, w := range ist.Waits {
			waits = append(waits, cloneInboxWait(w))
		}
		sort.Slice(waits, func(i, j int) bool { return waits[i].Inbox < waits[j].Inbox })
	}

	var closed []string
	if len(ist.Closed) > 0 {
		closed = make([]string, 0, len(ist.Closed))
		for inbox := range ist.Closed {
			closed = append(closed, inbox)
		}
		sort.Strings(closed)
	}

	var answered []statev2.InboxAnswer
	if len(ist.Answered) > 0 {
		answered = make([]statev2.InboxAnswer, 0, len(ist.Answered))
		for _, a := range ist.Answered {
			answered = append(answered, a)
		}
		sort.Slice(answered, func(i, j int) bool {
			if answered[i].Inbox != answered[j].Inbox {
				return answered[i].Inbox < answered[j].Inbox
			}
			return answered[i].WaitID < answered[j].WaitID
		})
	}

	return statev2.InboxWaitSet{
		Waits:    waits,
		Closed:   closed,
		Answered: answered,
	}, nil
}

// --- FinalizationClaimAdapter ---

// ClaimFinalization acquires a 24h token-fenced finalization claim.
// Fail-closed: returns ErrClaimFull rather than evicting live unexpired claims.
func (e *Engine) ClaimFinalization(_ context.Context, md statev2.Metadata) (statev2.FinalizationClaim, error) {
	stripe := uint32(e.index.SprigFor(md.ID.RunID))
	e.lifecycleMu.RLock(stripe)
	defer e.lifecycleMu.RUnlock(stripe)
	if e.closed.Load() {
		return statev2.FinalizationClaim{}, ErrEngineClosed
	}
	return e.claims.tryClaim(md, e.nowMS())
}

// --- Internal helpers ---

// stagedStepAppend captures every slab/header delta made by appending a single
// step + stack entry + StepDir slot (or inline append / inline->external
// promotion) so callers can either commit (freeing any replaced StepDir chunk)
// or roll back cleanly with zero leaked chunks and zero dangling handles on OOM.
type stagedStepAppend struct {
	inlineAppended     bool
	promotedFromInline bool
	prevInlineStepsLen uint16

	prevStepHead  SlabHandle
	prevStepTail  SlabHandle
	prevStepOff   uint32
	newStepHandle SlabHandle
	stepAppended  bool

	prevStackHead SlabHandle
	prevStackTail SlabHandle
	prevStackOff  uint32
	prevStackCnt  uint32
	stackAppended bool

	dirAllocated bool
	dirInserted  bool
	oldDirH      SlabHandle
	oldDirCap    uint32
	oldDirCount  uint32
	newDirH      SlabHandle
	dirSlotPos   uint32
}

func (s *stagedStepAppend) commit(alloc *SlabAllocator, hint uint32) {
	if s.dirAllocated && s.oldDirH != InvalidHandle {
		_ = alloc.FreeHint(s.oldDirH, hint)
		s.oldDirH = InvalidHandle
	}
}

func (s *stagedStepAppend) rollback(alloc *SlabAllocator, hdr *hotRunHeader, hint uint32) {
	if s.inlineAppended {
		hdr.InlineStepsLen = s.prevInlineStepsLen
		hdr.StackCount = s.prevStackCnt
		return
	}
	if s.promotedFromInline {
		freeChunkChain(alloc, hdr.StepHeadHandle, hint)
		if hdr.StepDirHandle != InvalidHandle {
			_ = alloc.FreeHint(hdr.StepDirHandle, hint)
		}
		freeChunkChain(alloc, hdr.StackHeadHandle, hint)
		hdr.StepHeadHandle = InvalidHandle
		hdr.StepTailHandle = InvalidHandle
		hdr.StepTailOffset = 0
		hdr.StepDirHandle = InvalidHandle
		hdr.StepDirCap = 0
		hdr.StepDirCount = 0
		hdr.StackHeadHandle = InvalidHandle
		hdr.StackTailHandle = InvalidHandle
		hdr.InlineStepsLen = s.prevInlineStepsLen
		hdr.StackCount = s.prevStackCnt
		return
	}

	// 1. Roll back StepDir (guard live-dir wipe with s.dirInserted so an error
	// inside stepDirInsertInto never clobbers slot 0 of a live StepDir).
	if s.dirAllocated {
		if s.newDirH != InvalidHandle {
			_ = alloc.FreeHint(s.newDirH, hint)
		}
		hdr.StepDirHandle = s.oldDirH
		hdr.StepDirCap = s.oldDirCap
		hdr.StepDirCount = s.oldDirCount
	} else if s.dirInserted && hdr.StepDirHandle != InvalidHandle {
		// Safe in open-addressed linear probing because no entry was inserted after dirSlotPos.
		if dirBuf, err := alloc.SliceHint(hdr.StepDirHandle, hint); err == nil {
			writeStepDirSlot(dirBuf, s.dirSlotPos, stepDirEntry{})
		}
		hdr.StepDirCount = s.oldDirCount
	}

	// 2. Roll back Stack append.
	if s.stackAppended {
		if hdr.StackTailHandle != s.prevStackTail {
			newStackH := hdr.StackTailHandle
			if s.prevStackTail != InvalidHandle {
				if prevChunk, err := alloc.SliceHint(s.prevStackTail, hint); err == nil {
					binary.LittleEndian.PutUint64(prevChunk[0:8], 0)
				}
			}
			if newStackH != InvalidHandle {
				_ = alloc.FreeHint(newStackH, hint)
			}
		} else if s.prevStackTail != InvalidHandle {
			if tailChunk, err := alloc.SliceHint(s.prevStackTail, hint); err == nil {
				binary.LittleEndian.PutUint32(tailChunk[8:12], s.prevStackOff)
				cnt := binary.LittleEndian.Uint32(tailChunk[12:16])
				if cnt > 0 {
					binary.LittleEndian.PutUint32(tailChunk[12:16], cnt-1)
				}
			}
		}
		hdr.StackHeadHandle = s.prevStackHead
		hdr.StackTailHandle = s.prevStackTail
		hdr.StackCount = s.prevStackCnt
	}

	// 3. Roll back Step frame append.
	if s.stepAppended {
		if hdr.StepTailHandle != s.prevStepTail {
			if s.prevStepTail != InvalidHandle {
				if prevChunk, err := alloc.SliceHint(s.prevStepTail, hint); err == nil {
					binary.LittleEndian.PutUint64(prevChunk[0:8], 0)
				}
			}
			freeChunkChain(alloc, s.newStepHandle, hint)
		} else if s.prevStepTail != InvalidHandle {
			if tailChunk, err := alloc.SliceHint(s.prevStepTail, hint); err == nil {
				binary.LittleEndian.PutUint32(tailChunk[8:12], s.prevStepOff)
			}
		}
		hdr.StepHeadHandle = s.prevStepHead
		hdr.StepTailHandle = s.prevStepTail
		hdr.StepTailOffset = s.prevStepOff
	}
}

// stageStepAndStackLocked appends stepID/data + stack entry + StepDir slot
// (inline inside HeadChunk when in inline mode and space allows, promoting
// seamlessly on overflow) without freeing any replaced StepDir chunk until
// commit() is called. On any error (including OOM), all newly allocated chunks
// are freed and hdr is restored identically to its pre-call state.
func (e *Engine) stageStepAndStackLocked(headChunk []byte, hdr *hotRunHeader, stepID string, data []byte, hint uint32) (*stagedStepAppend, error) {
	if len(stepID) > math.MaxUint16 {
		return nil, fmt.Errorf("engine: stepID length %d exceeds uint16", len(stepID))
	}

	if hdr.isStepsInline() {
		prevInlineLen := hdr.InlineStepsLen
		prevStackCnt := hdr.StackCount
		fitted, err := appendInlineStep(headChunk, hdr, stepID, data)
		if err != nil {
			return nil, err
		}
		if fitted {
			return &stagedStepAppend{
				inlineAppended:     true,
				prevInlineStepsLen: prevInlineLen,
				prevStackCnt:       prevStackCnt,
			}, nil
		}

		// Promote inline steps to external StepHead/StepDir/Stack + append new step atomically.
		tmp, err := promoteInlineSteps(e.alloc, headChunk, hdr, 1, hint)
		if err != nil {
			return nil, err
		}
		cleanupTmp := func() {
			freeChunkChain(e.alloc, tmp.StepHeadHandle, hint)
			if tmp.StepDirHandle != InvalidHandle {
				_ = e.alloc.FreeHint(tmp.StepDirHandle, hint)
			}
			freeChunkChain(e.alloc, tmp.StackHeadHandle, hint)
		}

		sh, off, fLen, err := appendFramedStep(e.alloc, &tmp, stepID, data, hint)
		if err != nil {
			cleanupTmp()
			return nil, err
		}
		if err := appendStackID(e.alloc, &tmp, stepID, hint); err != nil {
			cleanupTmp()
			return nil, err
		}
		var sFlags uint32
		if maybeInboxPayload(data) {
			sFlags |= stepDirFlagMaybeInbox
		}
		if _, err := stepDirInsertInto(e.alloc, tmp.StepDirHandle, tmp.StepDirCap, stepDirEntry{
			Hash:       stepIDHash(stepID),
			Handle:     sh,
			Offset:     off,
			FrameLen:   fLen,
			StackIndex: tmp.StackCount - 1,
			Flags:      sFlags,
		}, hint); err != nil {
			cleanupTmp()
			return nil, err
		}
		tmp.StepDirCount++
		*hdr = tmp
		return &stagedStepAppend{
			promotedFromInline: true,
			prevInlineStepsLen: prevInlineLen,
			prevStackCnt:       prevStackCnt,
		}, nil
	}

	var prevStackOff uint32
	if hdr.StackTailHandle != InvalidHandle {
		tc, err := e.alloc.SliceHint(hdr.StackTailHandle, hint)
		if err != nil {
			return nil, err
		}
		if len(tc) < chunkHeaderSize {
			return nil, ErrCorruptFrame
		}
		prevStackOff = binary.LittleEndian.Uint32(tc[8:12])
	}

	dirH, dirCap, oldDirH, dirAllocated, err := prepareStepDirCapacity(e.alloc, hdr, 1, hint)
	if err != nil {
		return nil, err
	}

	s := &stagedStepAppend{
		prevStepHead:  hdr.StepHeadHandle,
		prevStepTail:  hdr.StepTailHandle,
		prevStepOff:   hdr.StepTailOffset,
		prevStackHead: hdr.StackHeadHandle,
		prevStackTail: hdr.StackTailHandle,
		prevStackOff:  prevStackOff,
		prevStackCnt:  hdr.StackCount,
		dirAllocated:  dirAllocated,
		oldDirH:       oldDirH,
		oldDirCap:     hdr.StepDirCap,
		oldDirCount:   hdr.StepDirCount,
		newDirH:       dirH,
	}

	sh, off, fLen, err := appendFramedStep(e.alloc, hdr, stepID, data, hint)
	if err != nil {
		s.rollback(e.alloc, hdr, hint)
		return nil, err
	}
	s.newStepHandle = sh
	s.stepAppended = true

	if err := appendStackID(e.alloc, hdr, stepID, hint); err != nil {
		s.rollback(e.alloc, hdr, hint)
		return nil, err
	}
	s.stackAppended = true

	var sFlags uint32
	if maybeInboxPayload(data) {
		sFlags |= stepDirFlagMaybeInbox
	}
	pos, err := stepDirInsertInto(e.alloc, dirH, dirCap, stepDirEntry{
		Hash:       stepIDHash(stepID),
		Handle:     sh,
		Offset:     off,
		FrameLen:   fLen,
		StackIndex: hdr.StackCount - 1,
		Flags:      sFlags,
	}, hint)
	if err != nil {
		s.rollback(e.alloc, hdr, hint)
		return nil, err
	}
	s.dirInserted = true
	s.dirSlotPos = pos

	if dirAllocated {
		hdr.StepDirHandle = dirH
		hdr.StepDirCap = dirCap
	}
	hdr.StepDirCount++
	return s, nil
}

func (e *Engine) appendStepAndStackLocked(headChunk []byte, hdr *hotRunHeader, stepID string, data []byte, hint uint32) error {
	staged, err := e.stageStepAndStackLocked(headChunk, hdr, stepID, data, hint)
	if err != nil {
		return err
	}
	staged.commit(e.alloc, hint)
	return nil
}

func (e *Engine) lookupStepDataLocked(headChunk []byte, hdr *hotRunHeader, stepID string, hint uint32) ([]byte, bool, error) {
	if hdr.isStepsInline() {
		if hdr.InlineStepsLen == 0 {
			return nil, false, nil
		}
		return inlineStepLookup(headChunk, hdr, stepID)
	}
	slot, exists, err := stepDirLookup(e.alloc, hdr, stepID, hint)
	if err != nil || !exists {
		return nil, false, err
	}
	_, data, err := readStepFrame(e.alloc, slot.Handle, slot.Offset, slot.FrameLen, hint)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func (e *Engine) stepExistsLocked(headChunk []byte, hdr *hotRunHeader, stepID string, hint uint32) (bool, error) {
	if hdr.isStepsInline() {
		if hdr.InlineStepsLen == 0 {
			return false, nil
		}
		_, found, err := inlineStepLookup(headChunk, hdr, stepID)
		return found, err
	}
	_, exists, err := stepDirLookup(e.alloc, hdr, stepID, hint)
	return exists, err
}

func (e *Engine) readStackFromHeadLocked(headChunk []byte, hdr *hotRunHeader, hint uint32) ([]string, error) {
	if hdr.StackHeadHandle != InvalidHandle {
		return readStack(e.alloc, hdr, hint)
	}
	if hdr.InlineStepsLen > 0 {
		return readInlineStack(headChunk, hdr)
	}
	return []string{}, nil
}

func (e *Engine) loadMetadataLocked(headHandle SlabHandle, omitStackAndMetrics bool, hint uint32) (statev2.Metadata, error) {
	headChunk, err := e.alloc.SliceHint(headHandle, hint)
	if err != nil {
		return statev2.Metadata{}, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return statev2.Metadata{}, err
	}

	cfg := statev2.Config{
		FunctionVersion: int(hdr.FunctionVersion),
		RequestVersion:  int(hdr.RequestVersion),
		HasAI:           hdr.Flags&hdrFlagHasAI != 0,
		ForceStepPlan:   hdr.Flags&hdrFlagForceStepPlan != 0,
	}
	if hdr.Flags&hdrFlagStartedAtSet != 0 {
		cfg.StartedAt = time.UnixMilli(hdr.StartedAtMS).UTC()
	}
	if hdr.Flags&hdrFlagScheduledAtSet != 0 {
		cfg.ScheduledAt = time.UnixMilli(hdr.ScheduledAtMS).UTC()
	}

	var auxBytes []byte
	if hdr.MetaAuxHandle != InvalidHandle {
		auxBytes, err = readBlobChain(e.alloc, hdr.MetaAuxHandle, hint)
		if err != nil {
			return statev2.Metadata{}, err
		}
	} else if hdr.InlineMetaAuxLen > 0 {
		auxBytes = headChunk[hotRunHeaderSize : hotRunHeaderSize+int(hdr.InlineMetaAuxLen)]
	}
	if len(auxBytes) > 0 {
		if err := decodeMetaAux(auxBytes, &cfg); err != nil {
			return statev2.Metadata{}, err
		}
	}
	statev2.InitConfig(&cfg)

	md := statev2.Metadata{
		ID: statev2.ID{
			RunID:      hdr.RunID,
			FunctionID: hdr.FunctionID,
			Tenant: statev2.Tenant{
				AppID:     hdr.AppID,
				EnvID:     hdr.EnvID,
				AccountID: hdr.AccountID,
			},
		},
		Config: cfg,
		Metrics: statev2.RunMetrics{
			StateSize:          int(hdr.StateSize),
			EventSize:          int(hdr.EventSize),
			StepCount:          int(hdr.StepCount),
			MetadataSize:       int(hdr.MetadataSize),
			MetadataSizeLoaded: int(hdr.MetadataSize),
		},
	}

	if omitStackAndMetrics {
		md.Stack = nil
		md.Metrics.StepCount = 0
		md.Metrics.StateSize = 0
	} else {
		stack, err := e.readStackFromHeadLocked(headChunk, &hdr, hint)
		if err != nil {
			return statev2.Metadata{}, err
		}
		md.Stack = stack
	}
	return md, nil
}

func (e *Engine) loadEventsLocked(headHandle SlabHandle, hint uint32) ([]json.RawMessage, error) {
	headChunk, err := e.alloc.SliceHint(headHandle, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}
	if hdr.EventsHandle != InvalidHandle {
		buf, err := readBlobChain(e.alloc, hdr.EventsHandle, hint)
		if err != nil {
			return nil, err
		}
		return decodeEvents(buf)
	}
	if hdr.InlineEventsLen > 0 {
		off := hotRunHeaderSize + int(hdr.InlineMetaAuxLen)
		return decodeEvents(headChunk[off : off+int(hdr.InlineEventsLen)])
	}
	return decodeEvents(nil)
}

func (e *Engine) loadMergedStepsLocked(headHandle SlabHandle, hint uint32) (map[string]json.RawMessage, error) {
	headChunk, err := e.alloc.SliceHint(headHandle, hint)
	if err != nil {
		return nil, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return nil, err
	}
	initCap := int(hdr.StepCount)
	if initCap > 1024 {
		initCap = 1024
	}
	out := make(map[string]json.RawMessage, initCap)
	if hdr.StepInputsHandle != InvalidHandle {
		buf, err := readBlobChain(e.alloc, hdr.StepInputsHandle, hint)
		if err != nil {
			return nil, err
		}
		inputs, err := decodeStepInputs(buf)
		if err != nil {
			return nil, err
		}
		for k, rawIn := range inputs {
			inBytes := rawIn
			if len(inBytes) == 0 {
				inBytes = []byte("null")
			}
			wrapped := make([]byte, 0, len(inBytes)+10)
			wrapped = append(wrapped, `{"input":`...)
			wrapped = append(wrapped, inBytes...)
			wrapped = append(wrapped, '}')
			out[k] = wrapped
		}
	}
	if hdr.InlineStepsLen > 0 {
		if err := loadAllInlineSteps(headChunk, &hdr, out); err != nil {
			return nil, err
		}
	} else if hdr.StepHeadHandle != InvalidHandle {
		if err := loadAllStepsFromChain(e.alloc, hdr.StepHeadHandle, out, hint); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (e *Engine) buildStateLocked(headHandle SlabHandle, hint uint32) (statev2.State, error) {
	md, err := e.loadMetadataLocked(headHandle, false, hint)
	if err != nil {
		return statev2.State{}, err
	}
	evts, err := e.loadEventsLocked(headHandle, hint)
	if err != nil {
		return statev2.State{}, err
	}
	steps, err := e.loadMergedStepsLocked(headHandle, hint)
	if err != nil {
		return statev2.State{}, err
	}
	return statev2.State{
		Metadata: md,
		Events:   evts,
		Steps:    steps,
	}, nil
}

func (e *Engine) buildStateForEntryLocked(ent *RunIndexEntry, hint uint32) (statev2.State, error) {
	headH, _, err := e.hotHeadLocked(ent, hint)
	if err != nil {
		return statev2.State{}, err
	}
	return e.buildStateLocked(headH, hint)
}

func (e *Engine) extractIdemInfoForEntryLocked(ent *RunIndexEntry, fallback statev2.ID, hint uint32) (uuid.UUID, uuid.UUID, string, []string, bool, error) {
	headH := SlabHandle(ent.HotHandle)
	if headH == InvalidHandle {
		return fallback.Tenant.AccountID, fallback.FunctionID, "", nil, false, nil
	}
	return e.extractIdemInfoLocked(headH, hint)
}

// extractIdemInfoLocked reads (AccountID, FunctionID, Config.Idempotency,
// PrevIdemKeys, isMigrated) from a run's HeadChunk. When MetaAux spilled
// off-chunk (e.g. large Context) and has no PrevIdemKeys, it peeks only chunk 0
// of MetaAuxHandle to avoid copying the entire MetaAux blob on every Delete.
func (e *Engine) extractIdemInfoLocked(headHandle SlabHandle, hint uint32) (uuid.UUID, uuid.UUID, string, []string, bool, error) {
	headChunk, err := e.alloc.SliceHint(headHandle, hint)
	if err != nil {
		return uuid.Nil, uuid.Nil, "", nil, false, err
	}
	hdr, err := decodeHotRunHeader(headChunk)
	if err != nil {
		return uuid.Nil, uuid.Nil, "", nil, false, err
	}
	isMigrated := hdr.Flags&hdrFlagMigrated != 0
	if hdr.MetaAuxHandle != InvalidHandle {
		// Fast path: peek chunk 0 only when auxBitPrevIdemKeys is unset.
		c0, err := e.alloc.SliceHint(hdr.MetaAuxHandle, hint)
		if err != nil {
			return uuid.Nil, uuid.Nil, "", nil, false, err
		}
		if len(c0) >= chunkHeaderSize {
			used := int(binary.LittleEndian.Uint32(c0[8:12]))
			if used >= 4 && chunkHeaderSize+used <= len(c0) {
				payload0 := c0[chunkHeaderSize : chunkHeaderSize+used]
				bits := binary.LittleEndian.Uint16(payload0[0:2])
				n := int(binary.LittleEndian.Uint16(payload0[2:4]))
				if bits&auxBitPrevIdemKeys == 0 && 4+n <= len(payload0) {
					return hdr.AccountID, hdr.FunctionID, string(payload0[4 : 4+n]), nil, isMigrated, nil
				}
			}
		}
		// Full read when PrevIdemKeys is present or Idempotency spans past chunk 0.
		auxBytes, err := readBlobChain(e.alloc, hdr.MetaAuxHandle, hint)
		if err != nil {
			return uuid.Nil, uuid.Nil, "", nil, false, err
		}
		idem, prevKeys, err := extractIdemAndPrevKeysFromMetaAux(auxBytes)
		if err != nil {
			return uuid.Nil, uuid.Nil, "", nil, false, err
		}
		return hdr.AccountID, hdr.FunctionID, idem, prevKeys, isMigrated, nil
	}
	if hdr.InlineMetaAuxLen > 0 {
		auxBytes := headChunk[hotRunHeaderSize : hotRunHeaderSize+int(hdr.InlineMetaAuxLen)]
		idem, prevKeys, err := extractIdemAndPrevKeysFromMetaAux(auxBytes)
		if err != nil {
			return uuid.Nil, uuid.Nil, "", nil, false, err
		}
		return hdr.AccountID, hdr.FunctionID, idem, prevKeys, isMigrated, nil
	}
	return hdr.AccountID, hdr.FunctionID, "", nil, isMigrated, nil
}

// mergePrevIdemKeys collects oldKey and oldPrev (deduplicated, excluding empty
// strings and newKey) so Migrate overwrites preserve all prior keys for Delete.
func mergePrevIdemKeys(oldKey string, oldPrev []string, newKey string) []string {
	if oldKey == "" && len(oldPrev) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(oldPrev)+1)
	var out []string
	add := func(k string) {
		if k == "" || k == newKey {
			return
		}
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	for _, k := range oldPrev {
		add(k)
	}
	add(oldKey)
	return out
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (e *Engine) readPendingLocked(headChunk []byte, hdr *hotRunHeader, hint uint32) ([]string, error) {
	if hdr.PendingCount == 0 {
		return []string{}, nil
	}
	if hdr.PendingHandle != InvalidHandle {
		buf, err := readBlobChain(e.alloc, hdr.PendingHandle, hint)
		if err != nil {
			return nil, err
		}
		return decodePendingSet(buf)
	}
	if hdr.InlinePendingLen > 0 {
		return decodePendingSet(headChunk[len(headChunk)-int(hdr.InlinePendingLen):])
	}
	return nil, ErrCorruptFrame
}

func (e *Engine) applyPendingEncodedLocked(headChunk []byte, hdr *hotRunHeader, encoded []byte, cnt int, hint uint32) error {
	if cnt == 0 || len(encoded) == 0 {
		freeChunkChain(e.alloc, hdr.PendingHandle, hint)
		hdr.PendingHandle = InvalidHandle
		hdr.InlinePendingLen = 0
		hdr.PendingCount = 0
		return nil
	}
	if hdr.PendingHandle == InvalidHandle {
		// Inline pending: strictly shorter than previous InlinePendingLen, zero allocs.
		copy(headChunk[len(headChunk)-len(encoded):], encoded)
		hdr.InlinePendingLen = uint16(len(encoded))
		hdr.PendingCount = uint16(cnt)
		return nil
	}
	if err := rewriteBlobChainInPlace(e.alloc, hdr.PendingHandle, encoded, hint); err != nil {
		return err
	}
	hdr.PendingCount = uint16(cnt)
	return nil
}

func (e *Engine) isPendingLocked(headChunk []byte, hdr *hotRunHeader, stepID string, hint uint32) (bool, error) {
	if hdr.PendingCount == 0 {
		return false, nil
	}
	ids, err := e.readPendingLocked(headChunk, hdr, hint)
	if err != nil {
		return false, err
	}
	for _, p := range ids {
		if p == stepID {
			return true, nil
		}
	}
	return false, nil
}

// removePendingLocked removes stepID from hdr's Pending set by compacting the
// remaining entries IN PLACE inside HeadChunk (for inline pending) or inside
// the existing PendingHandle chunk chain (for external pending), freeing the
// chain when empty. Because removing an element strictly shrinks the encoded
// blob, this function NEVER allocates a new slab and can NEVER fail with OOM.
func (e *Engine) removePendingLocked(headChunk []byte, hdr *hotRunHeader, stepID string, hint uint32) error {
	if hdr.PendingCount == 0 {
		return nil
	}
	ids, err := e.readPendingLocked(headChunk, hdr, hint)
	if err != nil {
		return err
	}
	found := -1
	for i, p := range ids {
		if p == stepID {
			found = i
			break
		}
	}
	if found < 0 {
		return nil
	}
	next := append(ids[:found], ids[found+1:]...)
	if len(next) == 0 {
		freeChunkChain(e.alloc, hdr.PendingHandle, hint)
		hdr.PendingHandle = InvalidHandle
		hdr.InlinePendingLen = 0
		hdr.PendingCount = 0
		return nil
	}
	encoded, cnt, err := encodePendingSet(next)
	if err != nil {
		return err
	}
	if hdr.PendingHandle == InvalidHandle {
		// Inline pending: strictly shorter than previous InlinePendingLen, zero allocs.
		copy(headChunk[len(headChunk)-len(encoded):], encoded)
		hdr.InlinePendingLen = uint16(len(encoded))
		hdr.PendingCount = uint16(cnt)
		return nil
	}
	if err := rewriteBlobChainInPlace(e.alloc, hdr.PendingHandle, encoded, hint); err != nil {
		return err
	}
	hdr.PendingCount = uint16(cnt)
	return nil
}

func (e *Engine) loadInboxLocked(hdr *hotRunHeader, hint uint32) (*storedInboxState, error) {
	if hdr.InboxHandle == InvalidHandle {
		return newStoredInboxState(), nil
	}
	buf, err := readBlobChain(e.alloc, hdr.InboxHandle, hint)
	if err != nil {
		return nil, err
	}
	return decodeInboxState(buf)
}

func (e *Engine) stageInboxLocked(ist *storedInboxState, hint uint32) (SlabHandle, error) {
	encoded, err := encodeInboxState(ist)
	if err != nil {
		return InvalidHandle, err
	}
	return writeBlobChain(e.alloc, encoded, hint)
}

func (e *Engine) saveInboxLocked(hdr *hotRunHeader, ist *storedInboxState, hint uint32) error {
	newH, err := e.stageInboxLocked(ist, hint)
	if err != nil {
		return err
	}
	freeChunkChain(e.alloc, hdr.InboxHandle, hint)
	hdr.InboxHandle = newH
	return nil
}

func (e *Engine) inboxCutLocked(headChunk []byte, hdr *hotRunHeader, inbox, seen string, maxCount *int, hint uint32) (string, error) {
	if hdr.StackCount == 0 {
		return "", nil
	}

	// Fast L1-cache path when steps are stored inline inside HeadChunk.
	if hdr.isStepsInline() && hdr.InlineStepsLen > 0 {
		type inlineFrame struct {
			id    string
			frame []byte
			data  []byte
		}
		var frames [inlineMaxSteps]inlineFrame
		n := 0
		buf := inlineStepsSlice(headChunk, hdr)
		off := 0
		for off < len(buf) {
			if n >= inlineMaxSteps || off+stepFrameOverhead > len(buf) {
				return "", ErrCorruptFrame
			}
			idLen := int(binary.LittleEndian.Uint16(buf[off : off+2]))
			if off+stepFrameOverhead+idLen > len(buf) {
				return "", ErrCorruptFrame
			}
			dataLen := uint64(binary.LittleEndian.Uint32(buf[off+2+idLen : off+6+idLen]))
			fLen := uint64(stepFrameOverhead) + uint64(idLen) + dataLen
			if uint64(off)+fLen > uint64(len(buf)) {
				return "", ErrCorruptFrame
			}
			frames[n] = inlineFrame{
				id:    string(buf[off+2 : off+2+idLen]),
				frame: buf[off : off+int(fLen)],
				data:  buf[off+6+idLen : off+6+idLen+int(dataLen)],
			}
			n++
			off += int(fLen)
		}
		startIdx := 0
		if seen != "" {
			for i := n - 1; i >= 0; i-- {
				if frames[i].id == seen {
					startIdx = i + 1
					break
				}
			}
		}
		checkInline := func(idx int) (bool, error) {
			if !maybeInboxPayload(frames[idx].data) {
				return false, nil
			}
			_, verifiedData, err := decodeAndVerifyFrame(frames[idx].frame)
			if err != nil {
				return false, err
			}
			return isInboxMessageStep(verifiedData, inbox), nil
		}
		if maxCount == nil {
			for i := n - 1; i >= startIdx; i-- {
				ok, err := checkInline(i)
				if err != nil {
					return "", err
				}
				if ok {
					return frames[i].id, nil
				}
			}
			return "", nil
		}
		if *maxCount <= 0 {
			return "", nil
		}
		last := ""
		count := 0
		for i := startIdx; i < n; i++ {
			ok, err := checkInline(i)
			if err != nil {
				return "", err
			}
			if ok {
				last = frames[i].id
				count++
				if count >= *maxCount {
					return last, nil
				}
			}
		}
		return last, nil
	}

	stack, err := e.readStackFromHeadLocked(headChunk, hdr, hint)
	if err != nil {
		return "", err
	}
	startIdx := 0
	if seen != "" {
		for i := len(stack) - 1; i >= 0; i-- {
			if stack[i] == seen {
				startIdx = i + 1
				break
			}
		}
	}

	checkInbox := func(sid string) (bool, error) {
		slot, found, err := stepDirLookup(e.alloc, hdr, sid, hint)
		if err != nil || !found {
			return false, err
		}
		if slot.Flags&stepDirFlagMaybeInbox == 0 {
			return false, nil
		}
		_, data, err := readStepFrame(e.alloc, slot.Handle, slot.Offset, slot.FrameLen, hint)
		if err != nil {
			return false, err
		}
		return isInboxMessageStep(data, inbox), nil
	}

	if maxCount == nil {
		for i := len(stack) - 1; i >= startIdx; i-- {
			ok, err := checkInbox(stack[i])
			if err != nil {
				return "", err
			}
			if ok {
				return stack[i], nil
			}
		}
		return "", nil
	}
	if *maxCount <= 0 {
		return "", nil
	}
	last := ""
	count := 0
	for i := startIdx; i < len(stack); i++ {
		ok, err := checkInbox(stack[i])
		if err != nil {
			return "", err
		}
		if ok {
			last = stack[i]
			count++
			if count >= *maxCount {
				return last, nil
			}
		}
	}
	return last, nil
}

func (e *Engine) saveInboxCutLocked(headChunk []byte, hdr *hotRunHeader, stepID, cut string, hint uint32) error {
	if exists, err := e.stepExistsLocked(headChunk, hdr, stepID, hint); err != nil {
		return err
	} else if exists {
		return nil
	}
	var val []byte
	if cut == "" {
		val = []byte(`{"cut":null}`)
	} else {
		val, _ = json.Marshal(struct {
			Cut string `json:"cut"`
		}{Cut: cut})
	}
	if uint64(hdr.StateSize)+uint64(len(val)) > math.MaxUint32 {
		return ErrChunkTooLarge
	}
	if err := e.appendStepAndStackLocked(headChunk, hdr, stepID, val, hint); err != nil {
		return err
	}
	hdr.StepCount++
	hdr.StateSize += uint32(len(val))
	return nil
}

func (e *Engine) syncIndexEntry(hdr *hotRunHeader, ent *RunIndexEntry, nowSec uint32) {
	ent.StateSize = hdr.StateSize
	ent.StepCount = satUint16(hdr.StepCount)
	ent.MetadataSize = clampUint32Cache(hdr.MetadataSize)
	ent.DeferCount = satUint8(uint32(hdr.DeferCount))
	ent.PendingCount = satUint8(uint32(hdr.PendingCount))
	ent.Flags = indexFlagsFromHeader(hdr)
	bumpGeneration(ent)
	ent.LastTouchSec = nowSec
}

func bumpGeneration(ent *RunIndexEntry) {
	ent.Generation++
	if ent.Generation == 0 {
		ent.Generation = 1
	}
}

func clampInt16Cache(v int64) uint16 {
	if v < math.MinInt16 {
		return 0x8000 // two's-complement int16(math.MinInt16)
	}
	if v > math.MaxInt16 {
		return uint16(math.MaxInt16)
	}
	return uint16(int16(v))
}

func clampUint32Cache(v int64) uint32 {
	if v <= 0 {
		return 0
	}
	if v > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(v)
}

func indexFlagsFromHeader(hdr *hotRunHeader) uint8 {
	var f uint8
	if hdr.Flags&hdrFlagHasAI != 0 {
		f |= FlagHasAI
	}
	if hdr.Flags&hdrFlagForceStepPlan != 0 {
		f |= FlagForceStepPlan
	}
	if hdr.Flags&hdrFlagStartedAtSet != 0 {
		f |= FlagStartedAtSet
	}
	if hdr.DeferCount > 0 {
		f |= FlagHasDefers
	}
	if hdr.InboxHandle != InvalidHandle {
		f |= FlagHasInbox
	}
	return f
}

func startedAtDeltaSec(runID ulid.ULID, startedAtMS int64, set bool) uint32 {
	if !set || startedAtMS <= 0 {
		return 0
	}
	runSec := runID.Time() / 1000
	startSec := uint64(startedAtMS / 1000)
	if startSec <= runSec {
		return 0
	}
	diff := startSec - runSec
	if diff > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(diff)
}

func satUint16(v uint32) uint16 {
	if v > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(v)
}

func satUint8(v uint32) uint8 {
	if v > math.MaxUint8 {
		return math.MaxUint8
	}
	return uint8(v)
}

func cloneInboxWait(w statev2.InboxWait) statev2.InboxWait {
	out := w
	if w.Batch != nil {
		b := *w.Batch
		if b.Max != nil {
			m := *b.Max
			b.Max = &m
		}
		out.Batch = &b
	}
	if w.MaxAttempts != nil {
		ma := *w.MaxAttempts
		out.MaxAttempts = &ma
	}
	return out
}

// cloneMetadata returns a deep-cloned Metadata with Config initialized via
// statev2.InitConfig so callers invoking Config.EventID() never panic.
func cloneMetadata(md statev2.Metadata) statev2.Metadata {
	out := statev2.Metadata{
		ID: md.ID,
		Metrics: statev2.RunMetrics{
			StateSize:          md.Metrics.StateSize,
			EventSize:          md.Metrics.EventSize,
			StepCount:          md.Metrics.StepCount,
			MetadataSize:       md.Metrics.MetadataSize,
			MetadataSizeLoaded: md.Metrics.MetadataSizeLoaded,
		},
	}
	if md.Stack != nil {
		out.Stack = append([]string{}, md.Stack...)
	}
	cfg := statev2.Config{
		FunctionVersion: md.Config.FunctionVersion,
		SpanID:          md.Config.SpanID,
		StartedAt:       md.Config.StartedAt,
		ScheduledAt:     md.Config.ScheduledAt,
		RequestVersion:  md.Config.RequestVersion,
		Idempotency:     md.Config.Idempotency,
		HasAI:           md.Config.HasAI,
		ForceStepPlan:   md.Config.ForceStepPlan,
	}
	if md.Config.BatchID != nil {
		b := *md.Config.BatchID
		cfg.BatchID = &b
	}
	if md.Config.EventIDs != nil {
		cfg.EventIDs = append([]ulid.ULID{}, md.Config.EventIDs...)
	}
	if md.Config.ReplayID != nil {
		r := *md.Config.ReplayID
		cfg.ReplayID = &r
	}
	if md.Config.OriginalRunID != nil {
		o := *md.Config.OriginalRunID
		cfg.OriginalRunID = &o
	}
	if md.Config.PriorityFactor != nil {
		p := *md.Config.PriorityFactor
		cfg.PriorityFactor = &p
	}
	if md.Config.CustomConcurrencyKeys != nil {
		cfg.CustomConcurrencyKeys = append([]statev2.CustomConcurrency{}, md.Config.CustomConcurrencyKeys...)
	}
	if md.Config.Semaphores != nil {
		cfg.Semaphores = append(md.Config.Semaphores[:0:0], md.Config.Semaphores...)
	}
	if md.Config.Context != nil {
		if raw, err := json.Marshal(md.Config.Context); err == nil {
			var cp map[string]any
			if err := json.Unmarshal(raw, &cp); err == nil {
				cfg.Context = cp
			}
		}
	}
	statev2.InitConfig(&cfg)
	out.Config = cfg
	return out
}

// tombstoneState returns a cloned Metadata with ID.RunID set to origRunID and
// Config initialized via statev2.InitConfig so callers invoking Config.EventID()
// on ErrIdentifierTombstone never panic.
func tombstoneState(md statev2.Metadata, origRunID ulid.ULID) statev2.State {
	out := cloneMetadata(md)
	out.ID.RunID = origRunID
	return statev2.State{Metadata: out}
}

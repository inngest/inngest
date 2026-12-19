package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// Default Bloom filter sizing.
//
// All filters use k=4 Kirsch-Mitzenmacher probes over atomic.Uint64 bitsets
// and are lazily allocated ONLY on the first cold write/seed, so hot-only
// tables and unit tests allocate zero bytes. Rebuild thresholds default to
// numBits/10 (~1.17% FP at k=4) so lightly-spilled shards stay small (128 KiB)
// and scale up proportionally on rebuild up to maxBits.
const (
	// Cold items ('i'): starts at 128 KiB (1<<20 bits), scales up to 8 MiB (1<<26).
	coldItemBloomBaseBits = 1 << 20
	coldItemBloomMaxBits  = 1 << 26

	// Evicted runs ('t'): 64 KiB base, scales up to 512 KiB.
	coldRunBloomBaseBits = 1 << 19
	coldRunBloomMaxBits  = 1 << 22

	// Evicted singleton locks ('l'): 64 KiB base, scales up to 512 KiB.
	coldLockBloomBaseBits = 1 << 19
	coldLockBloomMaxBits  = 1 << 22

	// Evicted run items ('u'): 128 KiB base, scales up to 2 MiB.
	coldRunItemBloomBaseBits = 1 << 20
	coldRunItemBloomMaxBits  = 1 << 24

	// Evicted pending finalizes ('k'): 64 KiB base, scales up to 512 KiB.
	coldPendingFinBloomBaseBits = 1 << 19
	coldPendingFinBloomMaxBits  = 1 << 22
)

// unseededColdBloomBits is a package-level sentinel pointer stored in
// coldBloom.active when a filter is unseeded (conservative bypass). Encoding
// unseeded, seeded-empty (nil), and seeded-active (*coldBloomBits) in a single
// atomic.Pointer eliminates any two-atomic tearing race on lock-free MayContain.
var unseededColdBloomBits = &coldBloomBits{}

type coldBloomBits struct {
	words     []atomic.Uint64
	mask      uint64 // len(words)*64 - 1 (always power of two - 1)
	inserts   atomic.Int64
	rebuildAt int64
}

func newColdBloomBits(numBits uint64, rebuildAt int64) *coldBloomBits {
	if numBits < 64 {
		numBits = 64
	}
	return &coldBloomBits{
		words:     make([]atomic.Uint64, numBits>>6),
		mask:      numBits - 1,
		rebuildAt: rebuildAt,
	}
}

func mix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

// bloomHash16 derives two independent 64-bit hashes from a fixed 16-byte key
// with bijective cross-diffusion so structured keys (such as ULIDs sharing a
// 48-bit timestamp prefix) distribute uniformly across all bit positions.
func bloomHash16(k [16]byte) (uint64, uint64) {
	lo := binary.LittleEndian.Uint64(k[0:8])
	hi := binary.LittleEndian.Uint64(k[8:16])
	h1 := mix64(lo ^ (hi * 0x9e3779b97f4a7c15))
	h2 := mix64(hi^(lo*0xbf58476d1ce4e5b9)^0x94d049bb133111eb) | 1
	return h1, h2
}

// hashColdSingletonLockKey folds (ScopeL4, KeyHash) into a 16-byte Bloom key.
func hashColdSingletonLockKey(scopeL4, keyHash [16]byte) [16]byte {
	s0 := binary.LittleEndian.Uint64(scopeL4[0:8])
	s1 := binary.LittleEndian.Uint64(scopeL4[8:16])
	k0 := binary.LittleEndian.Uint64(keyHash[0:8])
	k1 := binary.LittleEndian.Uint64(keyHash[8:16])
	var out [16]byte
	binary.LittleEndian.PutUint64(out[0:8], mix64(s0^mix64(k0^0x9e3779b97f4a7c15)))
	binary.LittleEndian.PutUint64(out[8:16], mix64(s1^mix64(k1^0xbf58476d1ce4e5b9)))
	return out
}

func (b *coldBloomBits) set(k [16]byte) {
	h1, h2 := bloomHash16(k)
	mask := b.mask
	words := b.words

	b0 := h1 & mask
	words[b0>>6].Or(uint64(1) << (b0 & 63))
	b1 := (h1 + h2) & mask
	words[b1>>6].Or(uint64(1) << (b1 & 63))
	b2 := (h1 + 2*h2) & mask
	words[b2>>6].Or(uint64(1) << (b2 & 63))
	b3 := (h1 + 3*h2) & mask
	words[b3>>6].Or(uint64(1) << (b3 & 63))
}

func (b *coldBloomBits) test(k [16]byte) bool {
	h1, h2 := bloomHash16(k)
	mask := b.mask
	words := b.words

	b0 := h1 & mask
	if (words[b0>>6].Load() & (uint64(1) << (b0 & 63))) == 0 {
		return false
	}
	b1 := (h1 + h2) & mask
	if (words[b1>>6].Load() & (uint64(1) << (b1 & 63))) == 0 {
		return false
	}
	b2 := (h1 + 2*h2) & mask
	if (words[b2>>6].Load() & (uint64(1) << (b2 & 63))) == 0 {
		return false
	}
	b3 := (h1 + 3*h2) & mask
	return (words[b3>>6].Load() & (uint64(1) << (b3 & 63))) != 0
}

// AddDuringRebuild sets k in a rebuild-target bitset concurrently with any
// dual-writing Add calls.
func (b *coldBloomBits) AddDuringRebuild(k [16]byte) {
	b.set(k)
	b.inserts.Add(1)
}

func chooseColdBloomBits(baseBits, maxBits uint64, expectedLive int64) uint64 {
	numBits := baseBits
	if expectedLive <= 0 {
		return numBits
	}
	// Target ~12 bits per live key (~0.7% FP at k=4), rounded up to power of 2.
	want := uint64(expectedLive) * 12
	for numBits < maxBits && numBits < want {
		numBits <<= 1
	}
	if numBits > maxBits {
		numBits = maxBits
	}
	return numBits
}

// coldBloom is a lock-free-read, two-slot dual-write Bloom filter that maintains
// a strict zero-false-negative invariant across spills, evictions, checkpoint
// restores, and off-gate live-key rebuilds.
//
// Invariants:
//   - active encodes all three lifecycle states in a single atomic pointer:
//     unseededColdBloomBits (bypass -> true), nil (seeded-empty -> false),
//     or a live *coldBloomBits bitset.
//   - Every ColdIndex insertion calls Add/AddBatch BEFORE publishing its
//     spill/eviction epoch or incrementing cold counters.
//   - During an off-gate rebuild, Add/AddBatch dual-writes to both active and
//     building so swapping building -> active never loses a concurrent insert.
//   - MayContain is 100% lock-free (single atomic pointer load + 4 atomic bit loads).
type coldBloom struct {
	baseBits         uint64
	maxBits          uint64
	rebuildThreshold int64 // <= 0 means proportional (numBits / 10)

	needsRebuild atomic.Bool
	active       atomic.Pointer[coldBloomBits]
	building     atomic.Pointer[coldBloomBits]

	writeMu sync.Mutex // leaf mutex serializing writers and rebuild transitions; never taken by MayContain
}

func (b *coldBloom) init(baseBits, maxBits uint64, rebuildThreshold int64) {
	b.baseBits = baseBits
	b.maxBits = maxBits
	b.rebuildThreshold = rebuildThreshold
	b.active.Store(nil)
	b.building.Store(nil)
	b.needsRebuild.Store(false)
}

func (b *coldBloom) rebuildThresholdFor(numBits uint64) int64 {
	if b.rebuildThreshold > 0 {
		return b.rebuildThreshold
	}
	th := int64(numBits / 10)
	if th < 1 {
		th = 1
	}
	return th
}

// MayContain reports whether key may exist in the backing ColdIndex family.
// Returns true conservatively whenever the filter is unseeded.
func (b *coldBloom) MayContain(key [16]byte) bool {
	bits := b.active.Load()
	if bits == nil {
		return false
	}
	if bits == unseededColdBloomBits {
		return true
	}
	return bits.test(key)
}

func (b *coldBloom) IsSeeded() bool {
	return b.active.Load() != unseededColdBloomBits
}

func (b *coldBloom) HasAllocatedBits() bool {
	bits := b.active.Load()
	return bits != nil && bits != unseededColdBloomBits
}

func (b *coldBloom) NeedsRebuild() bool {
	return b.needsRebuild.Load()
}

func (b *coldBloom) AllocatedBytes() int64 {
	var total int64
	if bits := b.active.Load(); bits != nil && bits != unseededColdBloomBits {
		total += int64(len(bits.words)) * 8
	}
	if bld := b.building.Load(); bld != nil && bld != unseededColdBloomBits {
		total += int64(len(bld.words)) * 8
	}
	return total
}

func (b *coldBloom) Add(key [16]byte) {
	b.writeMu.Lock()
	cur := b.active.Load()
	if cur != unseededColdBloomBits {
		if cur == nil {
			cur = newColdBloomBits(b.baseBits, b.rebuildThresholdFor(b.baseBits))
			cur.set(key)
			cur.inserts.Store(1)
			if 1 >= cur.rebuildAt {
				b.needsRebuild.Store(true)
			}
			// Publish only after bits are set so concurrent readers never observe
			// an allocated bitset missing key.
			b.active.Store(cur)
		} else {
			cur.set(key)
			if cur.inserts.Add(1) >= cur.rebuildAt {
				b.needsRebuild.Store(true)
			}
		}
	}
	if bld := b.building.Load(); bld != nil {
		bld.set(key)
		bld.inserts.Add(1)
	}
	b.writeMu.Unlock()
}

func (b *coldBloom) AddBatch(keys [][16]byte) {
	if len(keys) == 0 {
		return
	}
	b.writeMu.Lock()
	cur := b.active.Load()
	if cur != unseededColdBloomBits {
		if cur == nil {
			cur = newColdBloomBits(b.baseBits, b.rebuildThresholdFor(b.baseBits))
			for _, k := range keys {
				cur.set(k)
			}
			cur.inserts.Store(int64(len(keys)))
			if int64(len(keys)) >= cur.rebuildAt {
				b.needsRebuild.Store(true)
			}
			b.active.Store(cur)
		} else {
			for _, k := range keys {
				cur.set(k)
			}
			if cur.inserts.Add(int64(len(keys))) >= cur.rebuildAt {
				b.needsRebuild.Store(true)
			}
		}
	}
	if bld := b.building.Load(); bld != nil {
		for _, k := range keys {
			bld.set(k)
		}
		bld.inserts.Add(int64(len(keys)))
	}
	b.writeMu.Unlock()
}

// AllocRebuildBits allocates a fresh target bitset strictly off all locks.
func (b *coldBloom) AllocRebuildBits(expectedLive int64) *coldBloomBits {
	numBits := chooseColdBloomBits(b.baseBits, b.maxBits, expectedLive)
	th := b.rebuildThresholdFor(numBits)
	return newColdBloomBits(numBits, max(th, expectedLive+th))
}

// InstallRebuildBits installs a pre-allocated target bitset into the building
// slot so concurrent Add/AddBatch calls dual-write into it while the caller
// populates it from live ColdIndex keys.
func (b *coldBloom) InstallRebuildBits(bld *coldBloomBits) {
	b.writeMu.Lock()
	b.building.Store(bld)
	b.writeMu.Unlock()
}

// BeginRebuild allocates and installs a fresh building bitset.
func (b *coldBloom) BeginRebuild(expectedLive int64) *coldBloomBits {
	bld := b.AllocRebuildBits(expectedLive)
	b.InstallRebuildBits(bld)
	return bld
}

// FinishRebuild atomically promotes bld to active if bld is still the active
// rebuild target (rejecting stale rebuilds superseded by ResetUnseeded,
// ResetSeededEmpty, or a newer rebuild). Returns true if promoted.
func (b *coldBloom) FinishRebuild(bld *coldBloomBits) bool {
	if bld == nil {
		return false
	}
	b.writeMu.Lock()
	if b.building.Load() != bld {
		b.writeMu.Unlock()
		return false
	}
	live := bld.inserts.Load()
	if live == 0 {
		b.active.Store(nil)
	} else {
		th := b.rebuildThresholdFor(uint64(len(bld.words)) << 6)
		bld.rebuildAt = max(th, live+th)
		b.active.Store(bld)
	}
	b.building.Store(nil)
	b.needsRebuild.Store(false)
	b.writeMu.Unlock()
	return true
}

// AbortRebuild discards an incomplete rebuild without disturbing active state.
func (b *coldBloom) AbortRebuild(bld *coldBloomBits) {
	b.writeMu.Lock()
	if b.building.Load() == bld {
		b.building.Store(nil)
	}
	b.writeMu.Unlock()
}

// ResetSeededEmpty clears the bitset and marks the filter seeded-empty.
// Callers must only invoke this when the backing ColdIndex family is known to
// have zero live keys under coldGateMu.
func (b *coldBloom) ResetSeededEmpty() {
	b.writeMu.Lock()
	b.active.Store(nil)
	b.building.Store(nil)
	b.needsRebuild.Store(false)
	b.writeMu.Unlock()
}

// ResetUnseeded switches active atomically to unseededColdBloomBits (always
// returning true on MayContain) and cancels any in-flight rebuild. Used during
// RestoreFromCheckpoint to remain 100% pure (zero disk I/O) while preserving
// zero false negatives.
func (b *coldBloom) ResetUnseeded() {
	b.writeMu.Lock()
	b.active.Store(unseededColdBloomBits)
	b.building.Store(nil)
	b.needsRebuild.Store(false)
	b.writeMu.Unlock()
}

// ============================================================================
// Table Bloom Helpers & Maintenance Seeding / Off-Gate Rebuild
// ============================================================================

func (t *Table) initColdBlooms() {
	t.coldItemBloom.init(coldItemBloomBaseBits, coldItemBloomMaxBits, 0)
	t.coldRunBloom.init(coldRunBloomBaseBits, coldRunBloomMaxBits, 0)
	t.coldLockBloom.init(coldLockBloomBaseBits, coldLockBloomMaxBits, 0)
	t.coldRunItemBloom.init(coldRunItemBloomBaseBits, coldRunItemBloomMaxBits, 0)
	t.coldPendingFinBloom.init(coldPendingFinBloomBaseBits, coldPendingFinBloomMaxBits, 0)
}

// resetAllColdBloomsUnseededLocked switches all 5 Bloom filters to conservative
// unseeded bypass and cancels any in-flight off-gate rebuild. Called at the
// start of restoreFromCheckpointUnlocked so mid-restore states or early errors
// never expose pre-restore bitsets.
func (t *Table) resetAllColdBloomsUnseededLocked() {
	t.coldItemBloom.ResetUnseeded()
	t.coldRunBloom.ResetUnseeded()
	t.coldLockBloom.ResetUnseeded()
	t.coldRunItemBloom.ResetUnseeded()
	t.coldPendingFinBloom.ResetUnseeded()
}

// syncColdBloomsAfterRestoreLocked finalizes Bloom states after
// RestoreFromCheckpoint restores cold counters. Strictly pure (zero disk I/O):
// non-empty cold families remain in conservative bypass (unseeded) until
// MaintainCold seeds them off-gate; empty families reset seeded-empty in O(1).
func (t *Table) syncColdBloomsAfterRestoreLocked() {
	if t.coldItemCount.Load() > 0 {
		t.coldItemBloom.ResetUnseeded()
	} else {
		t.coldItemBloom.ResetSeededEmpty()
	}
	if t.evictedRunCount.Load() > 0 {
		t.coldRunBloom.ResetUnseeded()
		t.coldLockBloom.ResetUnseeded()
		t.coldRunItemBloom.ResetUnseeded()
	} else {
		t.coldRunBloom.ResetSeededEmpty()
		t.coldLockBloom.ResetSeededEmpty()
		t.coldRunItemBloom.ResetSeededEmpty()
	}
	if t.evictedPendingFinCount.Load() > 0 {
		t.coldPendingFinBloom.ResetUnseeded()
	} else {
		t.coldPendingFinBloom.ResetSeededEmpty()
	}
}

func (t *Table) resetColdBloomsOnCloseLocked() {
	t.coldItemBloom.ResetSeededEmpty()
	t.coldRunBloom.ResetSeededEmpty()
	t.coldLockBloom.ResetSeededEmpty()
	t.coldRunItemBloom.ResetSeededEmpty()
	t.coldPendingFinBloom.ResetSeededEmpty()
}

// HasPendingColdBloomMaint reports whether any cold Bloom filter needs
// post-restore seeding, threshold rebuild, or empty-family reclamation.
func (t *Table) HasPendingColdBloomMaint() bool {
	if t == nil || t.coldIdx == nil {
		return false
	}
	stagedCancel := t.stagedRunCancelEpochLoad() != 0
	check := func(b *coldBloom, count int64) bool {
		if count <= 0 {
			return !stagedCancel && (!b.IsSeeded() || b.HasAllocatedBits())
		}
		return !b.IsSeeded() || b.NeedsRebuild()
	}
	if check(&t.coldItemBloom, t.coldItemCount.Load()) {
		return true
	}
	evRuns := t.evictedRunCount.Load()
	if check(&t.coldRunBloom, evRuns) || check(&t.coldLockBloom, evRuns) || check(&t.coldRunItemBloom, evRuns) {
		return true
	}
	if check(&t.coldPendingFinBloom, t.evictedPendingFinCount.Load()) {
		return true
	}
	return false
}

func (t *Table) coldItemBloomMayContain(itemKey queue.ItemKey) bool {
	return t.coldItemBloom.MayContain(itemKey)
}

func (t *Table) coldRunBloomMayContain(groupID [16]byte) bool {
	return t.coldRunBloom.MayContain(groupID)
}

func (t *Table) coldLockBloomMayContain(lk ColdSingletonLockKey) bool {
	return t.coldLockBloom.MayContain(hashColdSingletonLockKey(lk.ScopeL4, lk.KeyHash))
}

func (t *Table) coldRunItemBloomMayContain(itemKey queue.ItemKey) bool {
	return t.coldRunItemBloom.MayContain(itemKey)
}

func (t *Table) coldPendingFinBloomMayContain(itemKey queue.ItemKey) bool {
	return t.coldPendingFinBloom.MayContain(itemKey)
}

func (t *Table) coldItemBloomAddEntries(entries []ColdIndexEntry) {
	if len(entries) == 0 {
		return
	}
	if len(entries) == 1 {
		t.coldItemBloom.Add(entries[0].ItemIDHash)
		return
	}
	var stackBuf [64][16]byte
	var keys [][16]byte
	if len(entries) <= len(stackBuf) {
		keys = stackBuf[:len(entries)]
	} else {
		keys = make([][16]byte, len(entries))
	}
	for i := range entries {
		keys[i] = entries[i].ItemIDHash
	}
	t.coldItemBloom.AddBatch(keys)
}

func (t *Table) coldRunBloomsAddRuns(metas []ColdRunMeta) {
	if len(metas) == 0 {
		return
	}
	var (
		runStack  [32][16]byte
		lockStack [32][16]byte
		itemStack [32][16]byte
	)
	runKeys := runStack[:0]
	if len(metas) > len(runStack) {
		runKeys = make([][16]byte, 0, len(metas))
	}
	lockKeys := lockStack[:0]
	itemKeys := itemStack[:0]
	for i := range metas {
		m := &metas[i]
		runKeys = append(runKeys, m.GroupID)
		if m.HasSingleton {
			lockKeys = append(lockKeys, hashColdSingletonLockKey(m.Scope.L4, m.SingletonKey))
		}
		for j := range m.Items {
			itemKeys = append(itemKeys, m.Items[j].ItemIDHash)
		}
	}
	t.coldRunBloom.AddBatch(runKeys)
	t.coldLockBloom.AddBatch(lockKeys)
	t.coldRunItemBloom.AddBatch(itemKeys)
}

func (t *Table) coldPendingFinBloomAddEntries(pfs []ColdPendingFinalize) {
	if len(pfs) == 0 {
		return
	}
	var stackBuf [32][16]byte
	var keys [][16]byte
	if len(pfs) <= len(stackBuf) {
		keys = stackBuf[:len(pfs)]
	} else {
		keys = make([][16]byte, len(pfs))
	}
	for i := range pfs {
		keys[i] = queue.FinalizeItemKey(pfs[i].GroupID)
	}
	t.coldPendingFinBloom.AddBatch(keys)
}

func (t *Table) coldPendingFinBloomAddKeys(keys []queue.ItemKey) {
	if len(keys) == 0 {
		return
	}
	var stackBuf [32][16]byte
	var raw [][16]byte
	if len(keys) <= len(stackBuf) {
		raw = stackBuf[:len(keys)]
	} else {
		raw = make([][16]byte, len(keys))
	}
	for i := range keys {
		raw[i] = keys[i]
	}
	t.coldPendingFinBloom.AddBatch(raw)
}

// resetEmptyColdBloomsUnderColdGateLocked performs only O(1) empty-family
// resets under coldGateMu (zero Pebble I/O). Full rebuild/seed scans run
// strictly off coldGateMu in maintainColdBloomsOffGate.
func (t *Table) resetEmptyColdBloomsUnderColdGateLocked() {
	if t.coldIdx == nil || t.stagedRunCancelEpochLoad() != 0 {
		return
	}
	if t.coldItemCount.Load() <= 0 {
		if !t.coldItemBloom.IsSeeded() || t.coldItemBloom.HasAllocatedBits() {
			t.coldItemBloom.ResetSeededEmpty()
		}
	}
	if t.evictedRunCount.Load() <= 0 {
		if !t.coldRunBloom.IsSeeded() || t.coldRunBloom.HasAllocatedBits() {
			t.coldRunBloom.ResetSeededEmpty()
		}
		if !t.coldLockBloom.IsSeeded() || t.coldLockBloom.HasAllocatedBits() {
			t.coldLockBloom.ResetSeededEmpty()
		}
		if !t.coldRunItemBloom.IsSeeded() || t.coldRunItemBloom.HasAllocatedBits() {
			t.coldRunItemBloom.ResetSeededEmpty()
		}
	}
	if t.evictedPendingFinCount.Load() <= 0 {
		if !t.coldPendingFinBloom.IsSeeded() || t.coldPendingFinBloom.HasAllocatedBits() {
			t.coldPendingFinBloom.ResetSeededEmpty()
		}
	}
}

func (t *Table) needsColdBloomRebuildOffGate() bool {
	if t.coldItemCount.Load() > 0 && (!t.coldItemBloom.IsSeeded() || t.coldItemBloom.NeedsRebuild()) {
		return true
	}
	if t.evictedRunCount.Load() > 0 &&
		(!t.coldRunBloom.IsSeeded() || t.coldRunBloom.NeedsRebuild() ||
			!t.coldLockBloom.IsSeeded() || t.coldLockBloom.NeedsRebuild() ||
			!t.coldRunItemBloom.IsSeeded() || t.coldRunItemBloom.NeedsRebuild()) {
		return true
	}
	if t.evictedPendingFinCount.Load() > 0 && (!t.coldPendingFinBloom.IsSeeded() || t.coldPendingFinBloom.NeedsRebuild()) {
		return true
	}
	return false
}

// maintainColdBloomsOffGate seeds unseeded Bloom filters (after checkpoint
// restore) and rebuilds saturated filters strictly OFF coldGateMu so refills,
// spills, and checkpoints are never stalled by full Pebble scans.
//
// Protocol per family:
//  1. Allocate the target bitset strictly off all locks.
//  2. Briefly acquire coldGateMu (nanoseconds, zero I/O), check closed/restoreGen,
//     install the target bitset into building STRICTLY BEFORE sampling
//     (maxValid, aborted), then release coldGateMu.
//  3. Scan live keys off coldGateMu; any concurrent spill/eviction after step 2
//     dual-writes into building before publishing its epoch.
//  4. Verify !closed && restoreGen unchanged, then FinishRebuild (which verifies
//     building == bld under writeMu before promoting active).
func (t *Table) maintainColdBloomsOffGate(ctx context.Context) error {
	if t.coldIdx == nil || t.closed.Load() || ctx.Err() != nil {
		return nil
	}
	if !t.needsColdBloomRebuildOffGate() {
		return nil
	}
	if !t.bloomRebuildInFlight.CompareAndSwap(false, true) {
		return nil
	}
	defer t.bloomRebuildInFlight.Store(false)

	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	if coldItems := t.coldItemCount.Load(); coldItems > 0 && (!t.coldItemBloom.IsSeeded() || t.coldItemBloom.NeedsRebuild()) {
		recordErr(t.rebuildColdItemBloomOffGate(ctx, coldItems))
	}
	if ctx.Err() == nil && !t.closed.Load() {
		if evRuns := t.evictedRunCount.Load(); evRuns > 0 &&
			(!t.coldRunBloom.IsSeeded() || t.coldRunBloom.NeedsRebuild() ||
				!t.coldLockBloom.IsSeeded() || t.coldLockBloom.NeedsRebuild() ||
				!t.coldRunItemBloom.IsSeeded() || t.coldRunItemBloom.NeedsRebuild()) {
			recordErr(t.rebuildColdRunBloomsOffGate(ctx))
		}
	}
	if ctx.Err() == nil && !t.closed.Load() {
		if evPend := t.evictedPendingFinCount.Load(); evPend > 0 && (!t.coldPendingFinBloom.IsSeeded() || t.coldPendingFinBloom.NeedsRebuild()) {
			recordErr(t.rebuildColdPendingFinBloomOffGate(ctx, evPend))
		}
	}
	return firstErr
}

func (t *Table) rebuildColdItemBloomOffGate(ctx context.Context, expectedLive int64) error {
	// 1. Allocate target bitset strictly off all locks.
	bld := t.coldItemBloom.AllocRebuildBits(expectedLive)

	// 2. Install building STRICTLY BEFORE sampling (maxValid, aborted) under coldGateMu.
	t.coldGateMu.Lock()
	if t.closed.Load() || ctx.Err() != nil {
		t.coldGateMu.Unlock()
		return ctx.Err()
	}
	if t.coldItemCount.Load() <= 0 {
		if t.stagedRunCancelEpochLoad() == 0 {
			t.coldItemBloom.ResetSeededEmpty()
		}
		t.coldGateMu.Unlock()
		return nil
	}
	restoreGen := t.restoreGen.Load()
	t.coldItemBloom.InstallRebuildBits(bld)
	maxValid, aborted := t.coldIdxReadState()
	t.coldGateMu.Unlock()

	// 3. Scan live 'i' keys completely off coldGateMu.
	var (
		abortedByGen bool
		seen         int
	)
	err := t.coldIdx.ScanLiveItemKeys(ctx, maxValid, aborted, func(k queue.ItemKey) bool {
		seen++
		if seen&4095 == 0 {
			if t.closed.Load() || t.restoreGen.Load() != restoreGen {
				abortedByGen = true
				return false
			}
		}
		bld.AddDuringRebuild(k)
		return true
	})

	// 4. Promote only if scan completed cleanly for the same restoreGen.
	if err != nil {
		t.coldItemBloom.AbortRebuild(bld)
		if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
			return nil
		}
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.recordColdIdxErr(err)
		}
		return err
	}
	if abortedByGen || ctx.Err() != nil || t.closed.Load() || t.restoreGen.Load() != restoreGen {
		t.coldItemBloom.AbortRebuild(bld)
		return ctx.Err()
	}
	t.coldItemBloom.FinishRebuild(bld)
	return nil
}

func (t *Table) rebuildColdRunBloomsOffGate(ctx context.Context) error {
	// 1. Size each filter from exact evicted run/lock/item counts off all locks.
	evSt := t.runs.evictedState()
	runBld := t.coldRunBloom.AllocRebuildBits(evSt.RunCount)
	lockBld := t.coldLockBloom.AllocRebuildBits(evSt.SingletonLockCount)
	itemBld := t.coldRunItemBloom.AllocRebuildBits(evSt.RunItemCount)

	abortAll := func() {
		t.coldRunBloom.AbortRebuild(runBld)
		t.coldLockBloom.AbortRebuild(lockBld)
		t.coldRunItemBloom.AbortRebuild(itemBld)
	}

	// 2. Install building targets STRICTLY BEFORE sampling (maxValid, aborted).
	t.coldGateMu.Lock()
	if t.closed.Load() || ctx.Err() != nil {
		t.coldGateMu.Unlock()
		return ctx.Err()
	}
	if t.stagedRunCancelEpochLoad() != 0 {
		t.coldGateMu.Unlock()
		return nil
	}
	if t.evictedRunCount.Load() <= 0 {
		t.coldRunBloom.ResetSeededEmpty()
		t.coldLockBloom.ResetSeededEmpty()
		t.coldRunItemBloom.ResetSeededEmpty()
		t.coldGateMu.Unlock()
		return nil
	}
	restoreGen := t.restoreGen.Load()
	t.coldRunBloom.InstallRebuildBits(runBld)
	t.coldLockBloom.InstallRebuildBits(lockBld)
	t.coldRunItemBloom.InstallRebuildBits(itemBld)
	maxValid, aborted := t.coldIdxReadState()
	t.coldGateMu.Unlock()

	// 3. Paginate ListColdRunsAll strictly off coldGateMu with bounded physical keys.
	var (
		hasCursor      bool
		afterGID       [16]byte
		hasEpochCursor bool
		beforeEpoch    uint64
	)
	for {
		if err := ctx.Err(); err != nil {
			abortAll()
			return err
		}
		if t.closed.Load() || t.restoreGen.Load() != restoreGen {
			abortAll()
			return nil
		}
		res, err := t.coldIdx.ListColdRunsAll(ColdRunListAllOptions{
			HasCursor:       hasCursor,
			AfterGroupID:    afterGID,
			HasEpochCursor:  hasEpochCursor,
			BeforeEpoch:     beforeEpoch,
			Limit:           512,
			MaxPhysicalKeys: MaxColdCancelPhysicalKeys,
		}, maxValid, aborted)
		if err != nil {
			abortAll()
			if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
				return nil
			}
			t.recordColdIdxErr(err)
			return err
		}
		for i := range res.Runs {
			r := &res.Runs[i]
			runBld.AddDuringRebuild(r.GroupID)
			if r.HasSingleton {
				lockBld.AddDuringRebuild(hashColdSingletonLockKey(r.Scope.L4, r.SingletonKey))
			}
			for j := range r.Items {
				itemBld.AddDuringRebuild(r.Items[j].ItemIDHash)
			}
		}
		if !res.HasMore {
			break
		}
		hasCursor = res.HasNextCursor
		afterGID = res.NextAfterGroupID
		hasEpochCursor = res.HasNextEpochCursor
		beforeEpoch = res.NextBeforeEpoch
	}

	if ctx.Err() != nil || t.closed.Load() || t.restoreGen.Load() != restoreGen {
		abortAll()
		return ctx.Err()
	}
	t.coldRunBloom.FinishRebuild(runBld)
	t.coldLockBloom.FinishRebuild(lockBld)
	t.coldRunItemBloom.FinishRebuild(itemBld)
	return nil
}

func (t *Table) rebuildColdPendingFinBloomOffGate(ctx context.Context, expectedLive int64) error {
	// 1. Allocate target bitset strictly off all locks.
	bld := t.coldPendingFinBloom.AllocRebuildBits(expectedLive)

	// 2. Install building STRICTLY BEFORE sampling (maxValid, aborted).
	t.coldGateMu.Lock()
	if t.closed.Load() || ctx.Err() != nil {
		t.coldGateMu.Unlock()
		return ctx.Err()
	}
	if t.stagedRunCancelEpochLoad() != 0 {
		t.coldGateMu.Unlock()
		return nil
	}
	if t.evictedPendingFinCount.Load() <= 0 {
		t.coldPendingFinBloom.ResetSeededEmpty()
		t.coldGateMu.Unlock()
		return nil
	}
	restoreGen := t.restoreGen.Load()
	t.coldPendingFinBloom.InstallRebuildBits(bld)
	maxValid, aborted := t.coldIdxReadState()
	t.coldGateMu.Unlock()

	// 3. Paginate ListColdPendingFinalizes strictly off coldGateMu.
	var (
		hasCursor      bool
		afterLSN       uint64
		afterGID       [16]byte
		hasEpochCursor bool
		beforeEpoch    uint64
	)
	for {
		if err := ctx.Err(); err != nil {
			t.coldPendingFinBloom.AbortRebuild(bld)
			return err
		}
		if t.closed.Load() || t.restoreGen.Load() != restoreGen {
			t.coldPendingFinBloom.AbortRebuild(bld)
			return nil
		}
		res, err := t.coldIdx.ListColdPendingFinalizes(ColdPendingFinalizeListOptions{
			HasCursor:       hasCursor,
			AfterEnqueueLSN: afterLSN,
			AfterGroupID:    afterGID,
			HasEpochCursor:  hasEpochCursor,
			BeforeEpoch:     beforeEpoch,
			Limit:           512,
			MaxPhysicalKeys: MaxColdCancelPhysicalKeys,
		}, maxValid, aborted)
		if err != nil {
			t.coldPendingFinBloom.AbortRebuild(bld)
			if t.closed.Load() && errors.Is(err, ErrColdIndexClosed) {
				return nil
			}
			t.recordColdIdxErr(err)
			return err
		}
		for i := range res.Entries {
			bld.AddDuringRebuild(queue.FinalizeItemKey(res.Entries[i].GroupID))
		}
		if !res.HasMore {
			break
		}
		hasCursor = res.HasNextCursor
		afterLSN = res.NextAfterEnqueueLSN
		afterGID = res.NextAfterGroupID
		hasEpochCursor = res.HasNextEpochCursor
		beforeEpoch = res.NextBeforeEpoch
	}

	if ctx.Err() != nil || t.closed.Load() || t.restoreGen.Load() != restoreGen {
		t.coldPendingFinBloom.AbortRebuild(bld)
		return ctx.Err()
	}
	t.coldPendingFinBloom.FinishRebuild(bld)
	return nil
}

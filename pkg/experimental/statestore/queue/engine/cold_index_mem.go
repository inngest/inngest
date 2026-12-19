package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

const (
	memColdIndexSnapFilename  = "coldidx.mem"
	memColdIndexSnapMagic     = uint32(0x43494458) // "CIDX"
	memColdIndexSnapVersionV1 = uint8(1)
)

type memPtrKeyEntry struct {
	ptr     queue.PointerKey
	deleted bool
}

type memShallowEntry struct {
	item      ShallowFIFOItem
	delMaxMut uint64
	deleted   bool
}

type memReadyPtrEntry struct {
	coldCount int64
	deleted   bool
}

type memReadyScopeEntry struct {
	scope   queue.ScopePath
	deleted bool
}

var memColdIndexCRC32Table = crc32.MakeTable(crc32.Castagnoli)

// MemColdIndex is an in-memory implementation of ColdIndex intended for SimFS
// and unit tests. It implements identical spillEpoch_desc, aborted-epoch,
// maxSpillEpoch deferred delete, and 2-family snapshot export/import semantics
// as PebbleColdIndex.
type MemColdIndex struct {
	mu lockrank.Mutex[lockrank.QueueColdIndex]

	closed           bool
	maxWrittenEpoch  uint64
	committedEpoch   uint64
	scrubSealedEpoch uint64

	// items[itemKey][spillEpoch] -> full ColdIndexEntry (including ItemID)
	items map[queue.ItemKey]map[uint64]ColdIndexEntry
	// groups[groupID][itemKey][spillEpoch] -> compact ColdIndexEntry (ItemID == nil)
	groups map[[16]byte]map[queue.ItemKey]map[uint64]ColdIndexEntry
	// ptrKeys[ptrHash][spillEpoch] -> PointerKey or delete marker ('h')
	ptrKeys map[coldqueue.PointerHash]map[uint64]memPtrKeyEntry
	// ptrMetas[scopeL4][ptrHash][spillEpoch] -> ColdPointerMeta or delete marker ('p')
	ptrMetas map[[16]byte]map[coldqueue.PointerHash]map[uint64]ColdPointerMeta
	// shallow[slot][spillEpoch] -> ShallowFIFOItem or delete marker ('q')
	shallow map[shallowSlotKey]map[uint64]memShallowEntry
	// readyPtrs[scopeL4][key][spillEpoch] -> per-scope ready pointer or delete marker ('s')
	readyPtrs map[[16]byte]map[ColdReadyPtrKey]map[uint64]memReadyPtrEntry
	// readyScopes[key][spillEpoch] -> per-L4 ready scope head or delete marker ('r')
	readyScopes map[ColdReadyScopeKey]map[uint64]memReadyScopeEntry
	// Run-tracker and pending-finalize MVCC indexes ('t', 'l', 'u', 'v', 'w', 'f', 'k', 'x')
	// backed by B-trees for O(log N + MaxPhysicalKeys) scans.
	runs             memOrderedMVCC[[16]byte, ColdRunMeta]
	singletonLocks   memOrderedMVCC[ColdSingletonLockKey, [16]byte]
	runItems         memOrderedMVCC[queue.ItemKey, [16]byte]
	runPtrs          memOrderedMVCC[ColdRunPtrKey, struct{}]
	runScopeTS       memOrderedMVCC[ColdRunScopeTSKey, struct{}]
	pendingFins      memOrderedMVCC[coldPendingFinSlotKey, ColdPendingFinalize]
	pendingFinItems  memOrderedMVCC[queue.ItemKey, ColdPendingFinalize]
	pendingFinScopes memOrderedMVCC[coldPendingFinScopeKey, ColdPendingFinalize]
	// cutBindings[cutEpoch] -> durable 0x13 checkpoint cut binding ('b')
	cutBindings map[uint64]ColdCheckpointCutBinding

	nextPinID  uint64
	pinsByID   map[uint64][]byte
	installing bool
	incoming   map[string][]byte
	finalized  map[string]bool

	maxWrittenEpochAtomic atomic.Uint64
}

var _ ColdIndex = (*MemColdIndex)(nil)

func (*MemColdIndex) snapshotIndexTag() string {
	return "memidx"
}

// Quarantine clears in-memory index entries and epoch state.
func (m *MemColdIndex) Quarantine(_ uint64, _ time.Time, _ slog.Level, _ ...any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	m.items = make(map[queue.ItemKey]map[uint64]ColdIndexEntry)
	m.groups = make(map[[16]byte]map[queue.ItemKey]map[uint64]ColdIndexEntry)
	m.ptrKeys = make(map[coldqueue.PointerHash]map[uint64]memPtrKeyEntry)
	m.ptrMetas = make(map[[16]byte]map[coldqueue.PointerHash]map[uint64]ColdPointerMeta)
	m.shallow = make(map[shallowSlotKey]map[uint64]memShallowEntry)
	m.readyPtrs = make(map[[16]byte]map[ColdReadyPtrKey]map[uint64]memReadyPtrEntry)
	m.readyScopes = make(map[ColdReadyScopeKey]map[uint64]memReadyScopeEntry)
	m.resetRunIndexesLocked()
	m.cutBindings = make(map[uint64]ColdCheckpointCutBinding)
	m.maxWrittenEpoch = 0
	m.committedEpoch = 0
	m.scrubSealedEpoch = 0
	m.maxWrittenEpochAtomic.Store(0)
	m.installing = false
	m.incoming = nil
	m.finalized = nil
	return nil
}

// NewMemColdIndex constructs an empty in-memory ColdIndex.
func NewMemColdIndex() *MemColdIndex {
	m := &MemColdIndex{
		items:       make(map[queue.ItemKey]map[uint64]ColdIndexEntry),
		groups:      make(map[[16]byte]map[queue.ItemKey]map[uint64]ColdIndexEntry),
		ptrKeys:     make(map[coldqueue.PointerHash]map[uint64]memPtrKeyEntry),
		ptrMetas:    make(map[[16]byte]map[coldqueue.PointerHash]map[uint64]ColdPointerMeta),
		shallow:     make(map[shallowSlotKey]map[uint64]memShallowEntry),
		readyPtrs:   make(map[[16]byte]map[ColdReadyPtrKey]map[uint64]memReadyPtrEntry),
		readyScopes: make(map[ColdReadyScopeKey]map[uint64]memReadyScopeEntry),
		cutBindings: make(map[uint64]ColdCheckpointCutBinding),
		pinsByID:    make(map[uint64][]byte),
	}
	m.resetRunIndexesLocked()
	return m
}

func (m *MemColdIndex) checkWritableEpochLocked(epoch uint64) error {
	if epoch == 0 {
		return fmt.Errorf("statestore/queue: cold index epoch must be > 0: %w", ErrColdIndexInvalidArg)
	}
	if epoch <= m.scrubSealedEpoch {
		return fmt.Errorf("statestore/queue: cold index epoch %d <= scrub-sealed epoch %d: %w", epoch, m.scrubSealedEpoch, ErrColdIndexInvalidArg)
	}
	return nil
}

func cloneColdIndexEntry(e ColdIndexEntry, includeItemID bool) ColdIndexEntry {
	if includeItemID && len(e.ItemID) > 0 {
		e.ItemID = bytes.Clone(e.ItemID)
	} else {
		e.ItemID = nil
	}
	return e
}

// PutBatch stores entries tagged with spillEpoch and updates MaxWrittenEpoch.
func (m *MemColdIndex) PutBatch(spillEpoch uint64, entries []ColdIndexEntry) error {
	if spillEpoch == 0 {
		return fmt.Errorf("statestore/queue: cold index spillEpoch must be > 0: %w", ErrColdIndexInvalidArg)
	}
	for i := range entries {
		if len(entries[i].ItemID) > math.MaxUint16 {
			return fmt.Errorf("statestore/queue: cold index ItemID length %d exceeds uint16: %w", len(entries[i].ItemID), ErrColdIndexInvalidArg)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	if err := m.checkWritableEpochLocked(spillEpoch); err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}

	// Pre-validate same-epoch live-vs-delete collisions before mutating any map.
	for i := range entries {
		e := &entries[i]
		if byEp := m.items[e.ItemIDHash]; byEp != nil {
			if cur, exists := byEp[spillEpoch]; exists && cur.deleted {
				return fmt.Errorf("statestore/queue: cannot overwrite item delete marker with live record at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		if gItems := m.groups[e.GroupID]; gItems != nil {
			if byEp := gItems[e.ItemIDHash]; byEp != nil {
				if cur, exists := byEp[spillEpoch]; exists && cur.deleted {
					return fmt.Errorf("statestore/queue: cannot overwrite group delete marker with live record at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
				}
			}
		}
	}

	for i := range entries {
		e := cloneColdIndexEntry(entries[i], true)
		e.SpillEpoch = spillEpoch
		e.deleted = false

		byEpoch := m.items[e.ItemIDHash]
		if byEpoch == nil {
			byEpoch = make(map[uint64]ColdIndexEntry)
			m.items[e.ItemIDHash] = byEpoch
		}
		byEpoch[spillEpoch] = e

		gItems := m.groups[e.GroupID]
		if gItems == nil {
			gItems = make(map[queue.ItemKey]map[uint64]ColdIndexEntry)
			m.groups[e.GroupID] = gItems
		}
		gByEpoch := gItems[e.ItemIDHash]
		if gByEpoch == nil {
			gByEpoch = make(map[uint64]ColdIndexEntry)
			gItems[e.ItemIDHash] = gByEpoch
		}
		gByEpoch[spillEpoch] = cloneColdIndexEntry(e, false)
	}

	if spillEpoch > m.maxWrittenEpoch {
		m.maxWrittenEpoch = spillEpoch
		m.maxWrittenEpochAtomic.Store(spillEpoch)
	}
	return nil
}

// MarkDeleted records MVCC-epoch delete markers at retireEpoch for keys.
func (m *MemColdIndex) MarkDeleted(retireEpoch uint64, keys []ColdIndexDeleteKey) error {
	if retireEpoch == 0 {
		return fmt.Errorf("statestore/queue: cold index retireEpoch must be > 0: %w", ErrColdIndexInvalidArg)
	}
	itemMarkers, groupMarkers := mergeDeleteKeysForMark(keys)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	if err := m.checkWritableEpochLocked(retireEpoch); err != nil {
		return err
	}
	if len(itemMarkers) == 0 && len(groupMarkers) == 0 {
		return nil
	}

	// Pre-validate same-epoch live-vs-delete collisions before mutating any map.
	for i := range itemMarkers {
		if byEp := m.items[itemMarkers[i].ItemIDHash]; byEp != nil {
			if cur, exists := byEp[retireEpoch]; exists && !cur.deleted {
				return fmt.Errorf("statestore/queue: cannot overwrite live item record with delete marker at epoch %d: %w", retireEpoch, ErrColdIndexInvalidArg)
			}
		}
	}
	for i := range groupMarkers {
		if gItems := m.groups[groupMarkers[i].GroupID]; gItems != nil {
			if byEp := gItems[groupMarkers[i].ItemIDHash]; byEp != nil {
				if cur, exists := byEp[retireEpoch]; exists && !cur.deleted {
					return fmt.Errorf("statestore/queue: cannot overwrite live group record with delete marker at epoch %d: %w", retireEpoch, ErrColdIndexInvalidArg)
				}
			}
		}
	}

	for i := range itemMarkers {
		im := itemMarkers[i]
		byEpoch := m.items[im.ItemIDHash]
		if byEpoch == nil {
			byEpoch = make(map[uint64]ColdIndexEntry)
			m.items[im.ItemIDHash] = byEpoch
		}
		if cur, exists := byEpoch[retireEpoch]; exists && cur.deleted {
			im.MaxMutLSN = mergeColdIdxDeleteMaxMutLSN(cur.MutLSN, im.MaxMutLSN)
		}
		byEpoch[retireEpoch] = ColdIndexEntry{
			ItemIDHash: im.ItemIDHash,
			GroupID:    im.GroupID,
			MutLSN:     im.MaxMutLSN,
			SpillEpoch: retireEpoch,
			deleted:    true,
		}
	}
	for i := range groupMarkers {
		gm := groupMarkers[i]
		gItems := m.groups[gm.GroupID]
		if gItems == nil {
			gItems = make(map[queue.ItemKey]map[uint64]ColdIndexEntry)
			m.groups[gm.GroupID] = gItems
		}
		gByEpoch := gItems[gm.ItemIDHash]
		if gByEpoch == nil {
			gByEpoch = make(map[uint64]ColdIndexEntry)
			gItems[gm.ItemIDHash] = gByEpoch
		}
		if cur, exists := gByEpoch[retireEpoch]; exists && cur.deleted {
			gm.MaxMutLSN = mergeColdIdxDeleteMaxMutLSN(cur.MutLSN, gm.MaxMutLSN)
		}
		gByEpoch[retireEpoch] = ColdIndexEntry{
			ItemIDHash: gm.ItemIDHash,
			GroupID:    gm.GroupID,
			MutLSN:     gm.MaxMutLSN,
			SpillEpoch: retireEpoch,
			deleted:    true,
		}
	}

	if retireEpoch > m.maxWrittenEpoch {
		m.maxWrittenEpoch = retireEpoch
		m.maxWrittenEpochAtomic.Store(retireEpoch)
	}
	return nil
}

// DeleteKeys removes all item and group records for keys with
// spillEpoch <= maxSpillEpoch.
func (m *MemColdIndex) DeleteKeys(maxSpillEpoch uint64, keys []ColdIndexDeleteKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	if maxSpillEpoch == 0 || len(keys) == 0 {
		return nil
	}

	for i := range keys {
		k := &keys[i]
		if byEpoch := m.items[k.ItemIDHash]; byEpoch != nil {
			for ep, ent := range byEpoch {
				if ep > maxSpillEpoch {
					continue
				}
				if k.MaxMutLSN > 0 {
					if ent.deleted {
						if ent.MutLSN == 0 || ent.MutLSN > k.MaxMutLSN {
							continue
						}
					} else if ent.MutLSN > k.MaxMutLSN {
						continue
					}
				}
				delete(byEpoch, ep)
			}
			if len(byEpoch) == 0 {
				delete(m.items, k.ItemIDHash)
			}
		}
		if gItems := m.groups[k.GroupID]; gItems != nil {
			if gByEpoch := gItems[k.ItemIDHash]; gByEpoch != nil {
				for ep, ent := range gByEpoch {
					if ep > maxSpillEpoch {
						continue
					}
					if k.MaxMutLSN > 0 {
						if ent.deleted {
							if ent.MutLSN == 0 || ent.MutLSN > k.MaxMutLSN {
								continue
							}
						} else if ent.MutLSN > k.MaxMutLSN {
							continue
						}
					}
					delete(gByEpoch, ep)
				}
				if len(gByEpoch) == 0 {
					delete(gItems, k.ItemIDHash)
				}
			}
			if len(gItems) == 0 {
				delete(m.groups, k.GroupID)
			}
		}
	}
	return nil
}

// ScrubStep performs one bounded, cursor-resumable scrub pass over item ('i')
// and group ('g') records matching PebbleColdIndex.ScrubStep semantics.
func (m *MemColdIndex) ScrubStep(
	ctx context.Context,
	cursor *ColdIndexScrubCursor,
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	isDead func(ColdIndexEntry) bool,
) (ColdIndexScrubStats, error) {
	if isDead == nil {
		return m.ScrubStepWithPtrMeta(ctx, cursor, maxKeys, maxEpoch, aborted, nil)
	}
	return m.ScrubStepWithPtrMeta(ctx, cursor, maxKeys, maxEpoch, aborted, func(e ColdIndexEntry, _ ColdIndexScrubPtrInfo) bool {
		return isDead(e)
	})
}

func (m *MemColdIndex) ScrubStepWithPtrMeta(
	ctx context.Context,
	cursor *ColdIndexScrubCursor,
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	isDead func(ColdIndexEntry, ColdIndexScrubPtrInfo) bool,
) (ColdIndexScrubStats, error) {
	if cursor == nil {
		return ColdIndexScrubStats{}, fmt.Errorf("statestore/queue: nil cold index scrub cursor: %w", ErrColdIndexInvalidArg)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ColdIndexScrubStats{}, err
	}
	if maxKeys <= 0 {
		maxKeys = 4096
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdIndexScrubStats{}, ErrColdIndexClosed
	}
	if cursor.Phase >= coldIdxScrubPhaseDone {
		return ColdIndexScrubStats{Done: true}, nil
	}
	if maxEpoch == 0 {
		cursor.Phase = coldIdxScrubPhaseDone
		cursor.NextKey = nil
		return ColdIndexScrubStats{Done: true}, nil
	}
	if maxEpoch > m.scrubSealedEpoch {
		m.scrubSealedEpoch = maxEpoch
	}

	var stats ColdIndexScrubStats
	nextPhase := cursor.Phase
	nextKey := bytes.Clone(cursor.NextKey)

	var ptrCache map[coldqueue.PointerHash]ColdIndexScrubPtrInfo
	resolvePtrInfo := func(ptrHash coldqueue.PointerHash) ColdIndexScrubPtrInfo {
		if ptrCache != nil {
			if cached, ok := ptrCache[ptrHash]; ok {
				return cached
			}
		} else {
			ptrCache = make(map[coldqueue.PointerHash]ColdIndexScrubPtrInfo)
		}
		var info ColdIndexScrubPtrInfo
		if ptrKey, ok := resolveMemPointerKeyLocked(m.ptrKeys[ptrHash], maxEpoch, aborted); ok {
			info.Pointer = ptrKey
			info.HasPointerKey = true
			if byPtr := m.ptrMetas[ptrKey.Scope.L4]; byPtr != nil {
				if meta, hasMeta := resolveMemPointerMetaLocked(byPtr[ptrHash], maxEpoch, aborted); hasMeta && meta.ColdCount > 0 {
					info.HasLivePtrMeta = true
				}
			}
		}
		ptrCache[ptrHash] = info
		return info
	}

	scrubGroupVersions := func(byEpoch map[uint64]ColdIndexEntry) (scanned, deleted int) {
		epochs := make([]uint64, 0, len(byEpoch))
		for ep := range byEpoch {
			epochs = append(epochs, ep)
		}
		sort.Slice(epochs, func(i, j int) bool { return epochs[i] > epochs[j] })

		var deleteAll bool
		var maxDeletedMut uint64
		var kept ColdIndexEntry
		var toDelete []uint64
		for _, ep := range epochs {
			scanned++
			if ep > maxEpoch {
				continue
			}
			if IsEpochAborted(ep, aborted) {
				toDelete = append(toDelete, ep)
				continue
			}
			ent := byEpoch[ep]
			if ent.deleted {
				if ent.MutLSN == 0 {
					deleteAll = true
				} else if ent.MutLSN > maxDeletedMut {
					maxDeletedMut = ent.MutLSN
				}
				toDelete = append(toDelete, ep)
				continue
			}
			masked := deleteAll || (maxDeletedMut > 0 && ent.MutLSN <= maxDeletedMut)
			if masked || kept.supersedesLocation(&ent) || (isDead != nil && isDead(ent, resolvePtrInfo(ent.PointerHash))) {
				toDelete = append(toDelete, ep)
			} else {
				kept = ent
			}
		}
		for _, ep := range toDelete {
			delete(byEpoch, ep)
		}
		return scanned, len(toDelete)
	}

	if nextPhase == 0 {
		itemKeys := make([]queue.ItemKey, 0, len(m.items))
		var keyBuf [1 + 16]byte
		keyBuf[0] = coldIdxPrefixItem
		for ik := range m.items {
			if len(nextKey) > 0 {
				copy(keyBuf[1:17], ik[:])
				if bytes.Compare(keyBuf[:], nextKey) < 0 {
					continue
				}
			}
			itemKeys = append(itemKeys, ik)
		}
		sort.Slice(itemKeys, func(i, j int) bool { return itemKeys[i].Less(itemKeys[j]) })

		hitBudget := false
		for i, ik := range itemKeys {
			if err := ctx.Err(); err != nil {
				return ColdIndexScrubStats{}, err
			}
			byEpoch := m.items[ik]
			sc, dl := scrubGroupVersions(byEpoch)
			stats.Scanned += sc
			stats.Deleted += dl
			if len(byEpoch) == 0 {
				delete(m.items, ik)
			}
			if stats.Scanned >= maxKeys {
				if i+1 < len(itemKeys) {
					nk := make([]byte, 1+16)
					nk[0] = coldIdxPrefixItem
					copy(nk[1:17], itemKeys[i+1][:])
					nextKey = nk
					hitBudget = true
				}
				break
			}
		}
		if !hitBudget {
			nextPhase = 1
			nextKey = nil
		}
	}

	if nextPhase == 1 && stats.Scanned < maxKeys {
		var groupKeys []coldIdxGroupItemKey
		var keyBuf [1 + 16 + 16]byte
		keyBuf[0] = coldIdxPrefixGroup
		for gid, gItems := range m.groups {
			for ik := range gItems {
				if len(nextKey) > 0 {
					copy(keyBuf[1:17], gid[:])
					copy(keyBuf[17:33], ik[:])
					if bytes.Compare(keyBuf[:], nextKey) < 0 {
						continue
					}
				}
				groupKeys = append(groupKeys, coldIdxGroupItemKey{GroupID: gid, ItemIDHash: ik})
			}
		}
		sort.Slice(groupKeys, func(i, j int) bool {
			if c := bytes.Compare(groupKeys[i].GroupID[:], groupKeys[j].GroupID[:]); c != 0 {
				return c < 0
			}
			return groupKeys[i].ItemIDHash.Less(groupKeys[j].ItemIDHash)
		})

		hitBudget := false
		for i, gk := range groupKeys {
			if err := ctx.Err(); err != nil {
				return ColdIndexScrubStats{}, err
			}
			gItems := m.groups[gk.GroupID]
			byEpoch := gItems[gk.ItemIDHash]
			sc, dl := scrubGroupVersions(byEpoch)
			stats.Scanned += sc
			stats.Deleted += dl
			if len(byEpoch) == 0 {
				delete(gItems, gk.ItemIDHash)
				if len(gItems) == 0 {
					delete(m.groups, gk.GroupID)
				}
			}
			if stats.Scanned >= maxKeys {
				if i+1 < len(groupKeys) {
					nk := make([]byte, 1+16+16)
					nk[0] = coldIdxPrefixGroup
					copy(nk[1:17], groupKeys[i+1].GroupID[:])
					copy(nk[17:33], groupKeys[i+1].ItemIDHash[:])
					nextKey = nk
					hitBudget = true
				}
				break
			}
		}
		if !hitBudget {
			nextPhase = coldIdxScrubPhaseHash
			nextKey = nil
		}
	}

	if nextPhase >= coldIdxScrubPhaseHash && nextPhase < coldIdxScrubPhaseDone && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		var err error
		nextPhase, nextKey, err = m.scrubExtPhasesLocked(ctx, nextPhase, nextKey, maxKeys, maxEpoch, aborted, resolvePtrInfo, isDead, &stats)
		if err != nil {
			return ColdIndexScrubStats{}, err
		}
	}

	cursor.Phase = nextPhase
	cursor.NextKey = nextKey
	return stats, nil
}

func resolveMemColdEntry(byEpoch map[uint64]ColdIndexEntry, maxValidEpoch uint64, aborted []EpochRange) (ColdIndexEntry, bool) {
	if len(byEpoch) == 0 {
		return ColdIndexEntry{}, false
	}
	epochs := make([]uint64, 0, len(byEpoch))
	for ep := range byEpoch {
		if IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			epochs = append(epochs, ep)
		}
	}
	if len(epochs) == 0 {
		return ColdIndexEntry{}, false
	}
	sort.Slice(epochs, func(i, j int) bool { return epochs[i] > epochs[j] })
	var maxDeletedMut uint64
	for _, ep := range epochs {
		ent := byEpoch[ep]
		if ent.deleted {
			if ent.MutLSN == 0 {
				return ColdIndexEntry{}, false
			}
			if ent.MutLSN > maxDeletedMut {
				maxDeletedMut = ent.MutLSN
			}
			continue
		}
		if maxDeletedMut > 0 && ent.MutLSN <= maxDeletedMut {
			continue
		}
		return ent, true
	}
	return ColdIndexEntry{}, false
}

// GetItem returns the newest valid entry for itemKey under (maxValidEpoch, aborted).
func (m *MemColdIndex) GetItem(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdIndexEntry, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdIndexEntry{}, false, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 {
		return ColdIndexEntry{}, false, nil
	}

	best, ok := resolveMemColdEntry(m.items[itemKey], maxValidEpoch, aborted)
	if !ok {
		return ColdIndexEntry{}, false, nil
	}
	return cloneColdIndexEntry(best, true), true, nil
}

// GetItemsBatch resolves a batch of item keys under (maxValidEpoch, aborted).
// Returns nil when len(itemKeys) == 0; otherwise returns a slice aligned 1:1
// with itemKeys.
func (m *MemColdIndex) GetItemsBatch(itemKeys []queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) ([]ColdItemLookupResult, error) {
	if len(itemKeys) == 0 {
		return nil, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrColdIndexClosed
	}
	results := make([]ColdItemLookupResult, len(itemKeys))
	if maxValidEpoch == 0 {
		return results, nil
	}
	for i, itemKey := range itemKeys {
		if best, ok := resolveMemColdEntry(m.items[itemKey], maxValidEpoch, aborted); ok {
			results[i] = ColdItemLookupResult{
				Entry: cloneColdIndexEntry(best, true),
				Found: true,
			}
		}
	}
	return results, nil
}

// ScanLiveItemKeys invokes fn for each distinct ItemIDHash that has a live
// (non-deleted) 'i' record visible under (maxValidEpoch, aborted).
// Callbacks run strictly off m.mu.
func (m *MemColdIndex) ScanLiveItemKeys(ctx context.Context, maxValidEpoch uint64, aborted []EpochRange, fn func(queue.ItemKey) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrColdIndexClosed
	}
	if maxValidEpoch == 0 || len(m.items) == 0 {
		m.mu.Unlock()
		return nil
	}
	live := make([]queue.ItemKey, 0, len(m.items))
	for itemKey, byEpoch := range m.items {
		if _, ok := resolveMemColdEntry(byEpoch, maxValidEpoch, aborted); ok {
			live = append(live, itemKey)
		}
	}
	m.mu.Unlock()

	for i, k := range live {
		if i&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if !fn(k) {
			return nil
		}
	}
	return nil
}

// ItemsByGroup returns the newest valid entry per distinct ItemIDHash in
// groupID, sorted by ItemIDHash ascending with ItemID omitted.
func (m *MemColdIndex) ItemsByGroup(groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) ([]ColdIndexEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 {
		return nil, nil
	}

	gItems := m.groups[groupID]
	if len(gItems) == 0 {
		return nil, nil
	}

	out := make([]ColdIndexEntry, 0, len(gItems))
	for _, byEpoch := range gItems {
		if best, ok := resolveMemColdEntry(byEpoch, maxValidEpoch, aborted); ok {
			out = append(out, cloneColdIndexEntry(best, false))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ItemIDHash.Less(out[j].ItemIDHash)
	})
	return out, nil
}

// Flush checks context cancellation and closed state.
func (m *MemColdIndex) Flush(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	return nil
}

// MaxWrittenEpoch returns the highest spillEpoch written to this index.
func (m *MemColdIndex) MaxWrittenEpoch() uint64 {
	return m.maxWrittenEpochAtomic.Load()
}

func (m *MemColdIndex) CommittedEpoch() uint64 {
	m.mu.Lock()
	ep := m.committedEpoch
	m.mu.Unlock()
	return ep
}

// RecordCommittedEpoch records the latest checkpoint-committed spill epoch.
func (m *MemColdIndex) RecordCommittedEpoch(committedEpoch uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	m.committedEpoch = committedEpoch
	return nil
}

// BackgroundError always returns nil for MemColdIndex.
func (m *MemColdIndex) BackgroundError() error {
	return nil
}

// PinSnapshotWithHandle serializes the current in-memory index into an
// immutable snapshot buffer bound to a unique pin handle.
func (m *MemColdIndex) PinSnapshotWithHandle() (uint64, []ColdIndexSnapshotFile, func(), error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return 0, nil, nil, ErrColdIndexClosed
	}
	blob := m.encodeSnapshotLocked()
	m.nextPinID++
	pinID := m.nextPinID
	if m.pinsByID == nil {
		m.pinsByID = make(map[uint64][]byte)
	}
	m.pinsByID[pinID] = blob
	m.mu.Unlock()

	files := []ColdIndexSnapshotFile{
		{
			Name:     memColdIndexSnapFilename,
			Size:     int64(len(blob)),
			Checksum: crc32.Checksum(blob, memColdIndexCRC32Table),
		},
	}
	var once sync.Once
	unpin := func() {
		once.Do(func() {
			m.mu.Lock()
			delete(m.pinsByID, pinID)
			m.mu.Unlock()
		})
	}
	return pinID, files, unpin, nil
}

// ReadSnapshotChunkForPin reads bytes at offset off of name from pinID.
func (m *MemColdIndex) ReadSnapshotChunkForPin(pinID uint64, name string, off int64, buf []byte) (int, error) {
	if !validColdIndexSnapshotFilename(name) {
		return 0, fmt.Errorf("statestore/queue: invalid cold index snapshot filename %q: %w", name, ErrColdIndexInvalidArg)
	}
	if name != memColdIndexSnapFilename {
		return 0, fmt.Errorf("statestore/queue: mem cold index snapshot has no file %q", name)
	}
	if off < 0 {
		return 0, fmt.Errorf("statestore/queue: negative snapshot read offset %d: %w", off, ErrColdIndexInvalidArg)
	}

	m.mu.Lock()
	data, ok := m.pinsByID[pinID]
	m.mu.Unlock()
	if !ok {
		return 0, fmt.Errorf("statestore/queue: cold index snapshot pin %d is not active", pinID)
	}
	if off >= int64(len(data)) {
		return 0, io.EOF
	}
	n := copy(buf, data[off:])
	if off+int64(n) >= int64(len(data)) {
		return n, io.EOF
	}
	return n, nil
}

// WipeForInstall clears in-memory state and prepares an install staging area.
func (m *MemColdIndex) WipeForInstall() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	m.items = make(map[queue.ItemKey]map[uint64]ColdIndexEntry)
	m.groups = make(map[[16]byte]map[queue.ItemKey]map[uint64]ColdIndexEntry)
	m.ptrKeys = make(map[coldqueue.PointerHash]map[uint64]memPtrKeyEntry)
	m.ptrMetas = make(map[[16]byte]map[coldqueue.PointerHash]map[uint64]ColdPointerMeta)
	m.shallow = make(map[shallowSlotKey]map[uint64]memShallowEntry)
	m.readyPtrs = make(map[[16]byte]map[ColdReadyPtrKey]map[uint64]memReadyPtrEntry)
	m.readyScopes = make(map[ColdReadyScopeKey]map[uint64]memReadyScopeEntry)
	m.resetRunIndexesLocked()
	m.cutBindings = make(map[uint64]ColdCheckpointCutBinding)
	m.maxWrittenEpoch = 0
	m.committedEpoch = 0
	m.scrubSealedEpoch = 0
	m.maxWrittenEpochAtomic.Store(0)
	m.installing = true
	m.incoming = make(map[string][]byte)
	m.finalized = make(map[string]bool)
	return nil
}

// WriteSnapshotChunk writes data at offset off of file name in the install buffer.
func (m *MemColdIndex) WriteSnapshotChunk(name string, off int64, data []byte) error {
	if !validColdIndexSnapshotFilename(name) {
		return fmt.Errorf("statestore/queue: invalid cold index snapshot filename %q: %w", name, ErrColdIndexInvalidArg)
	}
	if off < 0 {
		return fmt.Errorf("statestore/queue: negative snapshot write offset %d: %w", off, ErrColdIndexInvalidArg)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	if !m.installing {
		return ErrColdIndexInstallNotActive
	}
	buf := m.incoming[name]
	if off == 0 && len(data) == 0 {
		if buf == nil {
			m.incoming[name] = []byte{}
		}
		return nil
	}
	end := off + int64(len(data))
	if end > int64(len(buf)) {
		grown := make([]byte, end)
		copy(grown, buf)
		buf = grown
	}
	copy(buf[off:], data)
	m.incoming[name] = buf
	return nil
}

// FinalizeSnapshotFile unconditionally verifies the Castagnoli CRC32C of file
// name against expectedChecksum (discarding corrupt data; 0 matches only
// empty files) and marks file name as finalized, creating an empty entry when
// name received no WriteSnapshotChunk calls.
func (m *MemColdIndex) FinalizeSnapshotFile(name string, expectedChecksum uint32) error {
	if !validColdIndexSnapshotFilename(name) {
		return fmt.Errorf("statestore/queue: invalid cold index snapshot filename %q: %w", name, ErrColdIndexInvalidArg)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	if !m.installing {
		return ErrColdIndexInstallNotActive
	}
	data, ok := m.incoming[name]
	if !ok {
		data = []byte{}
		m.incoming[name] = data
	}
	gotCRC := crc32.Checksum(data, memColdIndexCRC32Table)
	if gotCRC != expectedChecksum {
		delete(m.incoming, name)
		delete(m.finalized, name)
		return fmt.Errorf("%w: mem cold index file %q CRC mismatch (got 0x%08x, want 0x%08x)",
			coldqueue.ErrCorruptData, name, gotCRC, expectedChecksum)
	}
	m.finalized[name] = true
	return nil
}

// CommitSnapshotInstall validates and installs the staged "coldidx.mem" blob.
func (m *MemColdIndex) CommitSnapshotInstall() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	if !m.installing {
		return ErrColdIndexInstallNotActive
	}
	if !m.finalized[memColdIndexSnapFilename] {
		return fmt.Errorf("statestore/queue: mem cold index snapshot missing finalized %q", memColdIndexSnapFilename)
	}
	blob := m.incoming[memColdIndexSnapFilename]
	decoded, err := decodeMemColdIndexSnapshot(blob)
	if err != nil {
		return err
	}
	m.items = decoded.items
	m.groups = decoded.groups
	m.ptrKeys = decoded.ptrKeys
	m.ptrMetas = decoded.ptrMetas
	m.shallow = decoded.shallow
	m.readyPtrs = decoded.readyPtrs
	m.readyScopes = decoded.readyScopes
	m.runs = decoded.runs
	m.singletonLocks = decoded.singletonLocks
	m.runItems = decoded.runItems
	m.runPtrs = decoded.runPtrs
	m.runScopeTS = decoded.runScopeTS
	m.pendingFins = decoded.pendingFins
	m.pendingFinItems = decoded.pendingFinItems
	m.pendingFinScopes = decoded.pendingFinScopes
	m.cutBindings = decoded.cutBindings
	m.maxWrittenEpoch = decoded.maxWritten
	m.committedEpoch = decoded.committed
	m.scrubSealedEpoch = decoded.scrubSealed
	m.maxWrittenEpochAtomic.Store(decoded.maxWritten)
	m.installing = false
	m.incoming = nil
	m.finalized = nil
	return nil
}

// AbortSnapshotInstall discards any staged snapshot install state.
func (m *MemColdIndex) AbortSnapshotInstall() error {
	m.mu.Lock()
	m.installing = false
	m.incoming = nil
	m.finalized = nil
	m.mu.Unlock()
	return nil
}

// Close releases all in-memory state. Safe to call multiple times.
func (m *MemColdIndex) Close() error {
	m.mu.Lock()
	m.closed = true
	m.items = nil
	m.groups = nil
	m.ptrKeys = nil
	m.ptrMetas = nil
	m.shallow = nil
	m.readyPtrs = nil
	m.readyScopes = nil
	m.clearRunIndexesLocked()
	m.cutBindings = nil
	m.pinsByID = nil
	m.scrubSealedEpoch = 0
	m.installing = false
	m.incoming = nil
	m.finalized = nil
	m.mu.Unlock()
	return nil
}

func (m *MemColdIndex) encodeSnapshotLocked() []byte {
	type itemRec struct {
		key   queue.ItemKey
		epoch uint64
		entry ColdIndexEntry
	}
	type groupRec struct {
		group [16]byte
		key   queue.ItemKey
		epoch uint64
		entry ColdIndexEntry
	}

	var iRecs []itemRec
	for k, byEp := range m.items {
		for ep, e := range byEp {
			iRecs = append(iRecs, itemRec{key: k, epoch: ep, entry: e})
		}
	}
	sort.Slice(iRecs, func(i, j int) bool {
		if c := iRecs[i].key.Compare(iRecs[j].key); c != 0 {
			return c < 0
		}
		return iRecs[i].epoch > iRecs[j].epoch
	})

	var gRecs []groupRec
	for gid, gItems := range m.groups {
		for k, byEp := range gItems {
			for ep, e := range byEp {
				gRecs = append(gRecs, groupRec{group: gid, key: k, epoch: ep, entry: e})
			}
		}
	}
	sort.Slice(gRecs, func(i, j int) bool {
		if c := bytes.Compare(gRecs[i].group[:], gRecs[j].group[:]); c != 0 {
			return c < 0
		}
		if c := gRecs[i].key.Compare(gRecs[j].key); c != 0 {
			return c < 0
		}
		return gRecs[i].epoch > gRecs[j].epoch
	})

	buf := make([]byte, 0, 64+len(iRecs)*128+len(gRecs)*96)
	buf = binary.LittleEndian.AppendUint32(buf, memColdIndexSnapMagic)
	buf = append(buf, memColdIndexSnapVersionV1)
	buf = binary.LittleEndian.AppendUint64(buf, m.maxWrittenEpoch)
	buf = binary.LittleEndian.AppendUint64(buf, m.committedEpoch)

	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(iRecs)))
	var valScratch []byte
	for i := range iRecs {
		r := &iRecs[i]
		buf = append(buf, r.key[:]...)
		buf = binary.LittleEndian.AppendUint64(buf, r.epoch)
		valScratch = encodeColdIdxItemVal(valScratch, &r.entry)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(valScratch)))
		buf = append(buf, valScratch...)
	}

	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(gRecs)))
	var gVal [coldIdxGroupValLen]byte
	for i := range gRecs {
		r := &gRecs[i]
		buf = append(buf, r.group[:]...)
		buf = append(buf, r.key[:]...)
		buf = binary.LittleEndian.AppendUint64(buf, r.epoch)
		encodeColdIdxGroupVal(&gVal, &r.entry)
		buf = append(buf, gVal[:]...)
	}

	buf = m.appendSnapshotExtSectionsLocked(buf)

	sum := crc32.Checksum(buf, memColdIndexCRC32Table)
	buf = binary.LittleEndian.AppendUint32(buf, sum)
	return buf
}

type decodedMemColdIndexSnapshot struct {
	items           map[queue.ItemKey]map[uint64]ColdIndexEntry
	groups          map[[16]byte]map[queue.ItemKey]map[uint64]ColdIndexEntry
	ptrKeys         map[coldqueue.PointerHash]map[uint64]memPtrKeyEntry
	ptrMetas        map[[16]byte]map[coldqueue.PointerHash]map[uint64]ColdPointerMeta
	shallow         map[shallowSlotKey]map[uint64]memShallowEntry
	readyPtrs       map[[16]byte]map[ColdReadyPtrKey]map[uint64]memReadyPtrEntry
	readyScopes     map[ColdReadyScopeKey]map[uint64]memReadyScopeEntry
	runs             memOrderedMVCC[[16]byte, ColdRunMeta]
	singletonLocks   memOrderedMVCC[ColdSingletonLockKey, [16]byte]
	runItems         memOrderedMVCC[queue.ItemKey, [16]byte]
	runPtrs          memOrderedMVCC[ColdRunPtrKey, struct{}]
	runScopeTS       memOrderedMVCC[ColdRunScopeTSKey, struct{}]
	pendingFins      memOrderedMVCC[coldPendingFinSlotKey, ColdPendingFinalize]
	pendingFinItems  memOrderedMVCC[queue.ItemKey, ColdPendingFinalize]
	pendingFinScopes memOrderedMVCC[coldPendingFinScopeKey, ColdPendingFinalize]
	cutBindings      map[uint64]ColdCheckpointCutBinding
	maxWritten      uint64
	committed       uint64
	scrubSealed     uint64
}

func decodeMemColdIndexSnapshot(blob []byte) (*decodedMemColdIndexSnapshot, error) {
	// Header: magic(4)+ver(1)+maxWritten(8)+committed(8)+itemCount(4)+groupCount(4)+crc(4) = 33 min
	if len(blob) < 33 {
		return nil, fmt.Errorf("%w: mem cold index snapshot too short (%d bytes)", ErrColdIndexCorrupt, len(blob))
	}
	payload := blob[:len(blob)-4]
	wantCRC := binary.LittleEndian.Uint32(blob[len(blob)-4:])
	gotCRC := crc32.Checksum(payload, memColdIndexCRC32Table)
	if gotCRC != wantCRC {
		return nil, fmt.Errorf("%w: mem cold index snapshot crc mismatch", ErrColdIndexCorrupt)
	}

	off := 0
	magic := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	if magic != memColdIndexSnapMagic {
		return nil, fmt.Errorf("%w: mem cold index snapshot bad magic %#x", ErrColdIndexCorrupt, magic)
	}
	ver := payload[off]
	off++
	if ver != memColdIndexSnapVersionV1 {
		return nil, fmt.Errorf("%w: mem cold index snapshot unsupported version %d", ErrColdIndexCorrupt, ver)
	}
	out := &decodedMemColdIndexSnapshot{
		items:           make(map[queue.ItemKey]map[uint64]ColdIndexEntry),
		groups:          make(map[[16]byte]map[queue.ItemKey]map[uint64]ColdIndexEntry),
		ptrKeys:         make(map[coldqueue.PointerHash]map[uint64]memPtrKeyEntry),
		ptrMetas:        make(map[[16]byte]map[coldqueue.PointerHash]map[uint64]ColdPointerMeta),
		shallow:         make(map[shallowSlotKey]map[uint64]memShallowEntry),
		readyPtrs:       make(map[[16]byte]map[ColdReadyPtrKey]map[uint64]memReadyPtrEntry),
		readyScopes:     make(map[ColdReadyScopeKey]map[uint64]memReadyScopeEntry),
		runs:            newMemOrderedMVCC[[16]byte, ColdRunMeta](compareBytes16),
		singletonLocks:  newMemOrderedMVCC[ColdSingletonLockKey, [16]byte](compareSingletonLockKey),
		runItems:        newMemOrderedMVCC[queue.ItemKey, [16]byte](compareItemKey),
		runPtrs:         newMemOrderedMVCC[ColdRunPtrKey, struct{}](compareRunPtrKey),
		runScopeTS:      newMemOrderedMVCC[ColdRunScopeTSKey, struct{}](compareRunScopeTSKey),
		pendingFins:      newMemOrderedMVCC[coldPendingFinSlotKey, ColdPendingFinalize](comparePendingFinSlotKey),
		pendingFinItems:  newMemOrderedMVCC[queue.ItemKey, ColdPendingFinalize](compareItemKey),
		pendingFinScopes: newMemOrderedMVCC[coldPendingFinScopeKey, ColdPendingFinalize](comparePendingFinScopeKey),
		cutBindings:      make(map[uint64]ColdCheckpointCutBinding),
	}
	out.maxWritten = binary.LittleEndian.Uint64(payload[off : off+8])
	off += 8
	out.committed = binary.LittleEndian.Uint64(payload[off : off+8])
	off += 8

	if len(payload)-off < 4 {
		return nil, fmt.Errorf("%w: truncated item count", ErrColdIndexCorrupt)
	}
	itemCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range itemCount {
		if len(payload)-off < 16+8+4 {
			return nil, fmt.Errorf("%w: truncated item record header", ErrColdIndexCorrupt)
		}
		var itemKey queue.ItemKey
		copy(itemKey[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return nil, fmt.Errorf("%w: truncated item record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		entry, err := decodeColdIdxItemVal(itemKey, ep, payload[off:off+vLen])
		if err != nil {
			return nil, err
		}
		off += vLen

		byEp := out.items[itemKey]
		if byEp == nil {
			byEp = make(map[uint64]ColdIndexEntry)
			out.items[itemKey] = byEp
		}
		byEp[ep] = entry
	}

	if len(payload)-off < 4 {
		return nil, fmt.Errorf("%w: truncated group count", ErrColdIndexCorrupt)
	}
	groupCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range groupCount {
		if len(payload)-off < 16+16+8+coldIdxGroupValLen {
			return nil, fmt.Errorf("%w: truncated group record", ErrColdIndexCorrupt)
		}
		var gid [16]byte
		copy(gid[:], payload[off:off+16])
		off += 16
		var itemKey queue.ItemKey
		copy(itemKey[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		entry, err := decodeColdIdxGroupVal(gid, itemKey, ep, payload[off:off+coldIdxGroupValLen])
		if err != nil {
			return nil, err
		}
		off += coldIdxGroupValLen

		gItems := out.groups[gid]
		if gItems == nil {
			gItems = make(map[queue.ItemKey]map[uint64]ColdIndexEntry)
			out.groups[gid] = gItems
		}
		byEp := gItems[itemKey]
		if byEp == nil {
			byEp = make(map[uint64]ColdIndexEntry)
			gItems[itemKey] = byEp
		}
		byEp[ep] = entry
	}

	var err error
	off, err = decodeMemSnapshotExtSections(payload, off, out)
	if err != nil {
		return nil, err
	}
	if off != len(payload) {
		return nil, fmt.Errorf("%w: trailing bytes in mem cold index snapshot (%d)", ErrColdIndexCorrupt, len(payload)-off)
	}
	return out, nil
}

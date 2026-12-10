package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"sort"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

func validateMemPointerHashScopeMatchesLocked(byEp map[uint64]memPtrKeyEntry, expectedScopeL4 [16]byte) error {
	for _, ent := range byEp {
		if !ent.deleted && ent.ptr.Scope.L4 != expectedScopeL4 {
			return fmt.Errorf("statestore/queue: pointer hash belongs to different ScopeL4: %w", ErrColdIndexInvalidArg)
		}
	}
	return nil
}

// PutPointerMeta writes 'h' and 'p' records under spillEpoch and advances
// MaxWrittenEpoch.
func (m *MemColdIndex) PutPointerMeta(spillEpoch uint64, metas []ColdPointerMeta) error {
	return m.WriteSpillBatch(spillEpoch, ColdSpillBatch{PtrMetas: metas})
}

// MarkPointerMetaDeleted writes MVCC delete markers at retireEpoch for 'p'
// (and 'h' when includeHash is true) and advances MaxWrittenEpoch.
func (m *MemColdIndex) MarkPointerMetaDeleted(retireEpoch uint64, refs []ColdPointerKeyRef, includeHash bool) error {
	return m.WriteSpillBatch(retireEpoch, ColdSpillBatch{
		RetirePtrRefs: refs,
		RetirePtrHash: includeHash,
	})
}

// PutShallowFIFO writes shallow cold FIFO items into 'q' under spillEpoch.
func (m *MemColdIndex) PutShallowFIFO(spillEpoch uint64, items []ShallowFIFOItem) error {
	return m.WriteSpillBatch(spillEpoch, ColdSpillBatch{ShallowItems: items})
}

// MarkShallowFIFODeleted writes MVCC delete markers at retireEpoch for 'q' slots.
func (m *MemColdIndex) MarkShallowFIFODeleted(retireEpoch uint64, keys []ShallowFIFOKey) error {
	return m.WriteSpillBatch(retireEpoch, ColdSpillBatch{RetireShallowKeys: keys})
}

// WriteSpillBatch atomically validates and applies mixed live writes and
// retirement markers across 'i', 'g', 'h', 'p', and 'q' at spillEpoch.
func (m *MemColdIndex) WriteSpillBatch(spillEpoch uint64, batch ColdSpillBatch) error {
	if spillEpoch == 0 {
		return fmt.Errorf("statestore/queue: cold index spillEpoch must be > 0: %w", ErrColdIndexInvalidArg)
	}
	derivedPtrHashes, itemMarkers, groupMarkers, shallowMarkers, err := validateColdSpillBatch(&batch)
	if err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	if err := m.checkWritableEpochLocked(spillEpoch); err != nil {
		return err
	}
	if batch.isEmpty() {
		return nil
	}

	// Pre-validate ALL same-epoch live-vs-retire collisions BEFORE mutating any
	// map or maxWrittenEpoch so invalid batches are 100% atomic no-ops.
	for i := range batch.Items {
		e := &batch.Items[i]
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
	for i := range itemMarkers {
		if byEp := m.items[itemMarkers[i].ItemIDHash]; byEp != nil {
			if cur, exists := byEp[spillEpoch]; exists && !cur.deleted {
				return fmt.Errorf("statestore/queue: cannot overwrite live item record with delete marker at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
	}
	for i := range groupMarkers {
		if gItems := m.groups[groupMarkers[i].GroupID]; gItems != nil {
			if byEp := gItems[groupMarkers[i].ItemIDHash]; byEp != nil {
				if cur, exists := byEp[spillEpoch]; exists && !cur.deleted {
					return fmt.Errorf("statestore/queue: cannot overwrite live group record with delete marker at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
				}
			}
		}
	}
	for i := range batch.PtrMetas {
		ptrHash := derivedPtrHashes[i]
		scopeL4 := batch.PtrMetas[i].Pointer.Scope.L4
		if byEp := m.ptrKeys[ptrHash]; byEp != nil {
			if cur, exists := byEp[spillEpoch]; exists && cur.deleted {
				return fmt.Errorf("statestore/queue: cannot overwrite pointer hash delete marker with live record at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		if byPtr := m.ptrMetas[scopeL4]; byPtr != nil {
			if byEp := byPtr[ptrHash]; byEp != nil {
				if cur, exists := byEp[spillEpoch]; exists && cur.deleted {
					return fmt.Errorf("statestore/queue: cannot overwrite pointer meta delete marker with live record at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
				}
			}
		}
	}
	for i := range batch.RetirePtrRefs {
		ref := batch.RetirePtrRefs[i]
		if byPtr := m.ptrMetas[ref.ScopeL4]; byPtr != nil {
			if byEp := byPtr[ref.PointerHash]; byEp != nil {
				if cur, exists := byEp[spillEpoch]; exists && !cur.deleted {
					return fmt.Errorf("statestore/queue: cannot overwrite live pointer meta with delete marker at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
				}
			}
		}
		if batch.RetirePtrHash {
			if err := validateMemPointerHashScopeMatchesLocked(m.ptrKeys[ref.PointerHash], ref.ScopeL4); err != nil {
				return err
			}
			if byEp := m.ptrKeys[ref.PointerHash]; byEp != nil {
				if cur, exists := byEp[spillEpoch]; exists && !cur.deleted {
					return fmt.Errorf("statestore/queue: cannot overwrite live pointer hash with delete marker at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
				}
			}
		}
	}
	for i := range batch.ShallowItems {
		sk := shallowSlotKeyOfItem(&batch.ShallowItems[i])
		if byEp := m.shallow[sk]; byEp != nil {
			if cur, exists := byEp[spillEpoch]; exists && cur.deleted {
				return fmt.Errorf("statestore/queue: cannot overwrite shallow FIFO delete marker with live record at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
	}
	for i := range shallowMarkers {
		sk := shallowSlotKeyOfDelete(&shallowMarkers[i])
		if byEp := m.shallow[sk]; byEp != nil {
			if cur, exists := byEp[spillEpoch]; exists && !cur.deleted {
				return fmt.Errorf("statestore/queue: cannot overwrite live shallow FIFO record with delete marker at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
	}
	for i := range batch.ReadyPtrs {
		rk := readyPtrKeyOfEntry(&batch.ReadyPtrs[i])
		if byKey := m.readyPtrs[rk.ScopeL4]; byKey != nil {
			if byEp := byKey[rk]; byEp != nil {
				if cur, exists := byEp[spillEpoch]; exists && cur.deleted {
					return fmt.Errorf("statestore/queue: cannot overwrite ready pointer delete marker with live record at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
				}
			}
		}
	}
	for i := range batch.RetireReadyPtrKeys {
		rk := batch.RetireReadyPtrKeys[i]
		if byKey := m.readyPtrs[rk.ScopeL4]; byKey != nil {
			if byEp := byKey[rk]; byEp != nil {
				if cur, exists := byEp[spillEpoch]; exists && !cur.deleted {
					return fmt.Errorf("statestore/queue: cannot overwrite live ready pointer with delete marker at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
				}
			}
		}
	}
	for i := range batch.ReadyScopes {
		rk := readyScopeKeyOfEntry(&batch.ReadyScopes[i])
		if byEp := m.readyScopes[rk]; byEp != nil {
			if cur, exists := byEp[spillEpoch]; exists && cur.deleted {
				return fmt.Errorf("statestore/queue: cannot overwrite ready scope delete marker with live record at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
	}
	for i := range batch.RetireReadyScopeKeys {
		rk := batch.RetireReadyScopeKeys[i]
		if byEp := m.readyScopes[rk]; byEp != nil {
			if cur, exists := byEp[spillEpoch]; exists && !cur.deleted {
				return fmt.Errorf("statestore/queue: cannot overwrite live ready scope with delete marker at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
	}

	// All checks passed; apply mutations atomically under m.mu.
	for i := range batch.Items {
		e := cloneColdIndexEntry(batch.Items[i], true)
		e.SpillEpoch = spillEpoch
		e.deleted = false
		byEp := m.items[e.ItemIDHash]
		if byEp == nil {
			byEp = make(map[uint64]ColdIndexEntry)
			m.items[e.ItemIDHash] = byEp
		}
		byEp[spillEpoch] = e

		gItems := m.groups[e.GroupID]
		if gItems == nil {
			gItems = make(map[queue.ItemKey]map[uint64]ColdIndexEntry)
			m.groups[e.GroupID] = gItems
		}
		gByEp := gItems[e.ItemIDHash]
		if gByEp == nil {
			gByEp = make(map[uint64]ColdIndexEntry)
			gItems[e.ItemIDHash] = gByEp
		}
		gByEp[spillEpoch] = cloneColdIndexEntry(e, false)
	}

	for i := range itemMarkers {
		im := itemMarkers[i]
		byEp := m.items[im.ItemIDHash]
		if byEp == nil {
			byEp = make(map[uint64]ColdIndexEntry)
			m.items[im.ItemIDHash] = byEp
		}
		if cur, exists := byEp[spillEpoch]; exists && cur.deleted {
			im.MaxMutLSN = mergeColdIdxDeleteMaxMutLSN(cur.MutLSN, im.MaxMutLSN)
		}
		byEp[spillEpoch] = ColdIndexEntry{
			ItemIDHash: im.ItemIDHash,
			GroupID:    im.GroupID,
			MutLSN:     im.MaxMutLSN,
			SpillEpoch: spillEpoch,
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
		gByEp := gItems[gm.ItemIDHash]
		if gByEp == nil {
			gByEp = make(map[uint64]ColdIndexEntry)
			gItems[gm.ItemIDHash] = gByEp
		}
		if cur, exists := gByEp[spillEpoch]; exists && cur.deleted {
			gm.MaxMutLSN = mergeColdIdxDeleteMaxMutLSN(cur.MutLSN, gm.MaxMutLSN)
		}
		gByEp[spillEpoch] = ColdIndexEntry{
			ItemIDHash: gm.ItemIDHash,
			GroupID:    gm.GroupID,
			MutLSN:     gm.MaxMutLSN,
			SpillEpoch: spillEpoch,
			deleted:    true,
		}
	}

	for i := range batch.PtrMetas {
		pm := batch.PtrMetas[i]
		ptrHash := derivedPtrHashes[i]
		pm.PointerHash = ptrHash
		pm.SpillEpoch = spillEpoch
		pm.deleted = false

		hByEp := m.ptrKeys[ptrHash]
		if hByEp == nil {
			hByEp = make(map[uint64]memPtrKeyEntry)
			m.ptrKeys[ptrHash] = hByEp
		}
		hByEp[spillEpoch] = memPtrKeyEntry{ptr: pm.Pointer}

		scopeL4 := pm.Pointer.Scope.L4
		byPtr := m.ptrMetas[scopeL4]
		if byPtr == nil {
			byPtr = make(map[coldqueue.PointerHash]map[uint64]ColdPointerMeta)
			m.ptrMetas[scopeL4] = byPtr
		}
		pByEp := byPtr[ptrHash]
		if pByEp == nil {
			pByEp = make(map[uint64]ColdPointerMeta)
			byPtr[ptrHash] = pByEp
		}
		// Keep Pointer zeroed inside 'p' map so reads always verify against 'h'
		// for exact parity with PebbleColdIndex.
		pmStored := pm
		pmStored.Pointer = queue.PointerKey{}
		pByEp[spillEpoch] = pmStored
	}

	for i := range batch.RetirePtrRefs {
		ref := batch.RetirePtrRefs[i]
		byPtr := m.ptrMetas[ref.ScopeL4]
		if byPtr == nil {
			byPtr = make(map[coldqueue.PointerHash]map[uint64]ColdPointerMeta)
			m.ptrMetas[ref.ScopeL4] = byPtr
		}
		pByEp := byPtr[ref.PointerHash]
		if pByEp == nil {
			pByEp = make(map[uint64]ColdPointerMeta)
			byPtr[ref.PointerHash] = pByEp
		}
		pByEp[spillEpoch] = ColdPointerMeta{
			PointerHash: ref.PointerHash,
			SpillEpoch:  spillEpoch,
			deleted:     true,
		}
		if batch.RetirePtrHash {
			hByEp := m.ptrKeys[ref.PointerHash]
			if hByEp == nil {
				hByEp = make(map[uint64]memPtrKeyEntry)
				m.ptrKeys[ref.PointerHash] = hByEp
			}
			hByEp[spillEpoch] = memPtrKeyEntry{deleted: true}
		}
	}

	for i := range batch.ShallowItems {
		it := batch.ShallowItems[i]
		it.Item = cloneColdQueueItem(it.Item)
		it.Item.LastMutLSN = effectiveColdItemMutLSN(it.Item.EnqueueLSN, it.Item.LastMutLSN)
		it.SpillEpoch = spillEpoch
		it.deleted = false
		sk := shallowSlotKeyOfItem(&it)
		byEp := m.shallow[sk]
		if byEp == nil {
			byEp = make(map[uint64]memShallowEntry)
			m.shallow[sk] = byEp
		}
		byEp[spillEpoch] = memShallowEntry{item: it}
	}

	for i := range shallowMarkers {
		sm := shallowMarkers[i]
		sk := shallowSlotKeyOfDelete(&sm)
		byEp := m.shallow[sk]
		if byEp == nil {
			byEp = make(map[uint64]memShallowEntry)
			m.shallow[sk] = byEp
		}
		if cur, exists := byEp[spillEpoch]; exists && cur.deleted {
			sm.MaxMutLSN = mergeColdIdxDeleteMaxMutLSN(cur.delMaxMut, sm.MaxMutLSN)
		}
		byEp[spillEpoch] = memShallowEntry{
			delMaxMut: sm.MaxMutLSN,
			deleted:   true,
		}
	}

	for i := range batch.ReadyPtrs {
		rp := &batch.ReadyPtrs[i]
		rk := readyPtrKeyOfEntry(rp)
		if m.readyPtrs == nil {
			m.readyPtrs = make(map[[16]byte]map[ColdReadyPtrKey]map[uint64]memReadyPtrEntry)
		}
		byKey := m.readyPtrs[rk.ScopeL4]
		if byKey == nil {
			byKey = make(map[ColdReadyPtrKey]map[uint64]memReadyPtrEntry)
			m.readyPtrs[rk.ScopeL4] = byKey
		}
		byEp := byKey[rk]
		if byEp == nil {
			byEp = make(map[uint64]memReadyPtrEntry)
			byKey[rk] = byEp
		}
		byEp[spillEpoch] = memReadyPtrEntry{coldCount: rp.ColdCount}
	}

	for i := range batch.RetireReadyPtrKeys {
		rk := batch.RetireReadyPtrKeys[i]
		if m.readyPtrs == nil {
			m.readyPtrs = make(map[[16]byte]map[ColdReadyPtrKey]map[uint64]memReadyPtrEntry)
		}
		byKey := m.readyPtrs[rk.ScopeL4]
		if byKey == nil {
			byKey = make(map[ColdReadyPtrKey]map[uint64]memReadyPtrEntry)
			m.readyPtrs[rk.ScopeL4] = byKey
		}
		byEp := byKey[rk]
		if byEp == nil {
			byEp = make(map[uint64]memReadyPtrEntry)
			byKey[rk] = byEp
		}
		byEp[spillEpoch] = memReadyPtrEntry{deleted: true}
	}

	for i := range batch.ReadyScopes {
		rs := &batch.ReadyScopes[i]
		rk := readyScopeKeyOfEntry(rs)
		if m.readyScopes == nil {
			m.readyScopes = make(map[ColdReadyScopeKey]map[uint64]memReadyScopeEntry)
		}
		byEp := m.readyScopes[rk]
		if byEp == nil {
			byEp = make(map[uint64]memReadyScopeEntry)
			m.readyScopes[rk] = byEp
		}
		byEp[spillEpoch] = memReadyScopeEntry{scope: rs.Scope}
	}

	for i := range batch.RetireReadyScopeKeys {
		rk := batch.RetireReadyScopeKeys[i]
		if m.readyScopes == nil {
			m.readyScopes = make(map[ColdReadyScopeKey]map[uint64]memReadyScopeEntry)
		}
		byEp := m.readyScopes[rk]
		if byEp == nil {
			byEp = make(map[uint64]memReadyScopeEntry)
			m.readyScopes[rk] = byEp
		}
		byEp[spillEpoch] = memReadyScopeEntry{deleted: true}
	}

	if spillEpoch > m.maxWrittenEpoch {
		m.maxWrittenEpoch = spillEpoch
		m.maxWrittenEpochAtomic.Store(spillEpoch)
	}
	return nil
}

// DeletePointerMetaKeys physically removes 'p' (and optionally 'h') records
// with spillEpoch <= maxSpillEpoch without modifying MaxWrittenEpoch.
func (m *MemColdIndex) DeletePointerMetaKeys(maxSpillEpoch uint64, refs []ColdPointerKeyRef, includeHash bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	if maxSpillEpoch == 0 || len(refs) == 0 {
		return nil
	}
	if includeHash {
		for i := range refs {
			if err := validateMemPointerHashScopeMatchesLocked(m.ptrKeys[refs[i].PointerHash], refs[i].ScopeL4); err != nil {
				return err
			}
		}
	}

	for i := range refs {
		ref := &refs[i]
		if byPtr := m.ptrMetas[ref.ScopeL4]; byPtr != nil {
			if byEp := byPtr[ref.PointerHash]; byEp != nil {
				for ep := range byEp {
					if ep <= maxSpillEpoch {
						delete(byEp, ep)
					}
				}
				if len(byEp) == 0 {
					delete(byPtr, ref.PointerHash)
				}
			}
			if len(byPtr) == 0 {
				delete(m.ptrMetas, ref.ScopeL4)
			}
		}
		if includeHash {
			if byEp := m.ptrKeys[ref.PointerHash]; byEp != nil {
				for ep := range byEp {
					if ep <= maxSpillEpoch {
						delete(byEp, ep)
					}
				}
				if len(byEp) == 0 {
					delete(m.ptrKeys, ref.PointerHash)
				}
			}
		}
	}
	return nil
}

// DeleteShallowFIFOKeys physically removes 'q' records with
// spillEpoch <= maxSpillEpoch without modifying MaxWrittenEpoch.
func (m *MemColdIndex) DeleteShallowFIFOKeys(maxSpillEpoch uint64, keys []ShallowFIFOKey) error {
	for i := range keys {
		if err := validateShallowFIFOKey(&keys[i]); err != nil {
			return err
		}
	}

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
		sk := shallowSlotKeyOfDelete(k)
		if byEp := m.shallow[sk]; byEp != nil {
			for ep, ent := range byEp {
				if ep > maxSpillEpoch {
					continue
				}
				if k.MaxMutLSN > 0 {
					if ent.deleted {
						if ent.delMaxMut == 0 || ent.delMaxMut > k.MaxMutLSN {
							continue
						}
					} else if effectiveColdItemMutLSN(ent.item.Item.EnqueueLSN, ent.item.Item.LastMutLSN) > k.MaxMutLSN {
						continue
					}
				}
				delete(byEp, ep)
			}
			if len(byEp) == 0 {
				delete(m.shallow, sk)
			}
		}
	}
	return nil
}

func resolveMemPointerKeyLocked(byEp map[uint64]memPtrKeyEntry, maxValidEpoch uint64, aborted []EpochRange) (queue.PointerKey, bool) {
	if len(byEp) == 0 {
		return queue.PointerKey{}, false
	}
	var bestEp uint64
	var best memPtrKeyEntry
	found := false
	for ep, ent := range byEp {
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		if !found || ep > bestEp {
			bestEp = ep
			best = ent
			found = true
		}
	}
	if !found || best.deleted {
		return queue.PointerKey{}, false
	}
	return best.ptr, true
}

func resolveMemPointerMetaLocked(byEp map[uint64]ColdPointerMeta, maxValidEpoch uint64, aborted []EpochRange) (ColdPointerMeta, bool) {
	if len(byEp) == 0 {
		return ColdPointerMeta{}, false
	}
	var bestEp uint64
	var best ColdPointerMeta
	found := false
	for ep, ent := range byEp {
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		if !found || ep > bestEp {
			bestEp = ep
			best = ent
			found = true
		}
	}
	if !found || best.deleted {
		return ColdPointerMeta{}, false
	}
	return best, true
}

func resolveMemShallowLocked(byEp map[uint64]memShallowEntry, maxValidEpoch uint64, aborted []EpochRange) (ShallowFIFOItem, bool) {
	if len(byEp) == 0 {
		return ShallowFIFOItem{}, false
	}
	epochs := make([]uint64, 0, len(byEp))
	for ep := range byEp {
		if IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			epochs = append(epochs, ep)
		}
	}
	if len(epochs) == 0 {
		return ShallowFIFOItem{}, false
	}
	sort.Slice(epochs, func(i, j int) bool { return epochs[i] > epochs[j] })
	var maxDeletedMut uint64
	for _, ep := range epochs {
		ent := byEp[ep]
		if ent.deleted {
			if ent.delMaxMut == 0 {
				return ShallowFIFOItem{}, false
			}
			if ent.delMaxMut > maxDeletedMut {
				maxDeletedMut = ent.delMaxMut
			}
			continue
		}
		effMut := effectiveColdItemMutLSN(ent.item.Item.EnqueueLSN, ent.item.Item.LastMutLSN)
		if maxDeletedMut > 0 && effMut <= maxDeletedMut {
			continue
		}
		out := ent.item
		out.Item = cloneColdQueueItem(out.Item)
		return out, true
	}
	return ShallowFIFOItem{}, false
}

// GetPointerKey resolves ptrHash -> PointerKey under (maxValidEpoch, aborted).
func (m *MemColdIndex) GetPointerKey(ptrHash coldqueue.PointerHash, maxValidEpoch uint64, aborted []EpochRange) (queue.PointerKey, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return queue.PointerKey{}, false, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 {
		return queue.PointerKey{}, false, nil
	}
	ptr, ok := resolveMemPointerKeyLocked(m.ptrKeys[ptrHash], maxValidEpoch, aborted)
	return ptr, ok, nil
}

// GetPointerMeta resolves 'p' and 'h' atomically under m.mu.
func (m *MemColdIndex) GetPointerMeta(scopeL4 [16]byte, ptrHash coldqueue.PointerHash, maxValidEpoch uint64, aborted []EpochRange) (ColdPointerMeta, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdPointerMeta{}, false, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 {
		return ColdPointerMeta{}, false, nil
	}
	byPtr := m.ptrMetas[scopeL4]
	if byPtr == nil {
		return ColdPointerMeta{}, false, nil
	}
	meta, ok := resolveMemPointerMetaLocked(byPtr[ptrHash], maxValidEpoch, aborted)
	if !ok {
		return ColdPointerMeta{}, false, nil
	}
	ptrKey, hasHash := resolveMemPointerKeyLocked(m.ptrKeys[ptrHash], maxValidEpoch, aborted)
	if !hasHash {
		return ColdPointerMeta{}, false, fmt.Errorf("%w: live pointer meta %x missing 'h' record", ErrColdIndexCorrupt, ptrHash)
	}
	if ptrKey.Scope.L4 != scopeL4 || ptrKey.PointerHash() != ptrHash {
		return ColdPointerMeta{}, false, fmt.Errorf("%w: pointer meta %x mismatched 'h' record", ErrColdIndexCorrupt, ptrHash)
	}
	meta.Pointer = ptrKey
	return meta, true, nil
}

// ListPointerMetaByScope returns up to opts.Limit live ColdPointerMeta records
// under opts.ScopeL4 ordered by PointerHash ascending.
func (m *MemColdIndex) ListPointerMetaByScope(opts ColdPointerListOptions, maxValidEpoch uint64, aborted []EpochRange) ([]ColdPointerMeta, bool, error) {
	if err := validateColdPointerListOptions(&opts); err != nil {
		return nil, false, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, false, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 {
		return nil, false, nil
	}

	byPtr := m.ptrMetas[opts.ScopeL4]
	if len(byPtr) == 0 {
		return nil, false, nil
	}
	hashes := make([]coldqueue.PointerHash, 0, len(byPtr))
	for h := range byPtr {
		if opts.HasCursor && h.Compare(opts.CursorAfter) <= 0 {
			continue
		}
		hashes = append(hashes, h)
	}
	sort.Slice(hashes, func(i, j int) bool { return hashes[i].Compare(hashes[j]) < 0 })

	var out []ColdPointerMeta
	for _, ptrHash := range hashes {
		meta, ok := resolveMemPointerMetaLocked(byPtr[ptrHash], maxValidEpoch, aborted)
		if !ok {
			continue
		}
		ptrKey, hasHash := resolveMemPointerKeyLocked(m.ptrKeys[ptrHash], maxValidEpoch, aborted)
		if !hasHash {
			return nil, false, fmt.Errorf("%w: live pointer meta %x missing 'h' record", ErrColdIndexCorrupt, ptrHash)
		}
		if ptrKey.Scope.L4 != opts.ScopeL4 || ptrKey.PointerHash() != ptrHash {
			return nil, false, fmt.Errorf("%w: pointer meta %x mismatched 'h' record", ErrColdIndexCorrupt, ptrHash)
		}
		if opts.ScopeLevel != 0 && !pointerMatchesScopePath(ptrKey, opts.ScopeFilter, opts.ScopeLevel) {
			continue
		}
		if len(out) == opts.Limit {
			return out, true, nil
		}
		meta.Pointer = ptrKey
		out = append(out, meta)
	}
	return out, false, nil
}

// ListPointerMetaAll returns up to opts.Limit live ColdPointerMeta records
// across all ScopeL4 values in canonical (ScopeL4 ASC, PointerHash ASC) order.
func (m *MemColdIndex) ListPointerMetaAll(opts ColdPointerListAllOptions, maxValidEpoch uint64, aborted []EpochRange) ([]ColdPointerMeta, bool, error) {
	if err := validateColdPointerListAllOptions(&opts); err != nil {
		return nil, false, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, false, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 {
		return nil, false, nil
	}

	type ptrPair struct {
		scopeL4 [16]byte
		ptrHash coldqueue.PointerHash
	}
	var pairs []ptrPair
	for scopeL4, byPtr := range m.ptrMetas {
		if opts.HasCursor && bytes.Compare(scopeL4[:], opts.CursorAfterScopeL4[:]) < 0 {
			continue
		}
		for h := range byPtr {
			if opts.HasCursor && scopeL4 == opts.CursorAfterScopeL4 && h.Compare(opts.CursorAfterPointerHash) <= 0 {
				continue
			}
			pairs = append(pairs, ptrPair{scopeL4: scopeL4, ptrHash: h})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if c := bytes.Compare(pairs[i].scopeL4[:], pairs[j].scopeL4[:]); c != 0 {
			return c < 0
		}
		return pairs[i].ptrHash.Compare(pairs[j].ptrHash) < 0
	})

	var out []ColdPointerMeta
	for _, pp := range pairs {
		meta, ok := resolveMemPointerMetaLocked(m.ptrMetas[pp.scopeL4][pp.ptrHash], maxValidEpoch, aborted)
		if !ok {
			continue
		}
		ptrKey, hasHash := resolveMemPointerKeyLocked(m.ptrKeys[pp.ptrHash], maxValidEpoch, aborted)
		if !hasHash {
			return nil, false, fmt.Errorf("%w: live pointer meta %x missing 'h' record", ErrColdIndexCorrupt, pp.ptrHash)
		}
		if ptrKey.Scope.L4 != pp.scopeL4 || ptrKey.PointerHash() != pp.ptrHash {
			return nil, false, fmt.Errorf("%w: pointer meta %x mismatched 'h' record", ErrColdIndexCorrupt, pp.ptrHash)
		}
		if opts.ScopeLevel != 0 && !pointerMatchesScopePath(ptrKey, opts.ScopeFilter, opts.ScopeLevel) {
			continue
		}
		if len(out) == opts.Limit {
			return out, true, nil
		}
		meta.Pointer = ptrKey
		out = append(out, meta)
	}
	return out, false, nil
}

// ScanShallowFIFO returns up to opts.Limit live shallow cold FIFO items in
// strict (AtMS ASC, ItemIDHash ASC) order for (opts.PointerHash, opts.Lane).
func (m *MemColdIndex) ScanShallowFIFO(opts ShallowFIFOScanOptions, maxValidEpoch uint64, aborted []EpochRange) ([]ShallowFIFOItem, error) {
	if err := validateShallowFIFOScanOptions(&opts); err != nil {
		return nil, err
	}
	if opts.HasFromMS && opts.HasUntilMS && opts.FromMS > opts.UntilMS {
		return nil, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 {
		return nil, nil
	}

	var slots []shallowSlotKey
	for sk := range m.shallow {
		if sk.PointerHash != opts.PointerHash || sk.Lane != opts.Lane {
			continue
		}
		if opts.HasFromMS && sk.AtMS < opts.FromMS {
			continue
		}
		if opts.HasUntilMS && sk.AtMS > opts.UntilMS {
			continue
		}
		slots = append(slots, sk)
	}
	sort.Slice(slots, func(i, j int) bool {
		if slots[i].AtMS != slots[j].AtMS {
			return slots[i].AtMS < slots[j].AtMS
		}
		return slots[i].ItemIDHash.Less(slots[j].ItemIDHash)
	})

	var out []ShallowFIFOItem
	for _, sk := range slots {
		if item, ok := resolveMemShallowLocked(m.shallow[sk], maxValidEpoch, aborted); ok {
			out = append(out, item)
			if len(out) >= opts.Limit {
				break
			}
		}
	}
	return out, nil
}

// DeleteReadyKeys physically removes 's' and 'r' records with
// spillEpoch <= maxEpoch without modifying MaxWrittenEpoch.
func (m *MemColdIndex) DeleteReadyKeys(maxEpoch uint64, ptrKeys []ColdReadyPtrKey, scopeKeys []ColdReadyScopeKey) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	if maxEpoch == 0 || (len(ptrKeys) == 0 && len(scopeKeys) == 0) {
		return nil
	}

	for i := range ptrKeys {
		k := ptrKeys[i]
		if byKey := m.readyPtrs[k.ScopeL4]; byKey != nil {
			if byEp := byKey[k]; byEp != nil {
				for ep := range byEp {
					if ep <= maxEpoch {
						delete(byEp, ep)
					}
				}
				if len(byEp) == 0 {
					delete(byKey, k)
				}
			}
			if len(byKey) == 0 {
				delete(m.readyPtrs, k.ScopeL4)
			}
		}
	}

	for i := range scopeKeys {
		k := scopeKeys[i]
		if byEp := m.readyScopes[k]; byEp != nil {
			for ep := range byEp {
				if ep <= maxEpoch {
					delete(byEp, ep)
				}
			}
			if len(byEp) == 0 {
				delete(m.readyScopes, k)
			}
		}
	}
	return nil
}

type memReadyPtrVer struct {
	epoch uint64
	ent   memReadyPtrEntry
}

type memReadyPtrSlotSnap struct {
	key      ColdReadyPtrKey
	versions []memReadyPtrVer // sorted by epoch DESC
}

type memReadyScopeVer struct {
	epoch uint64
	ent   memReadyScopeEntry
}

type memReadyScopeSlotSnap struct {
	key      ColdReadyScopeKey
	versions []memReadyScopeVer // sorted by epoch DESC
}

type memPtrKeyVer struct {
	epoch uint64
	ent   memPtrKeyEntry
}

type memReadyScanSnapshot struct {
	resumedR []memReadyScopeVer
	rSlots   []memReadyScopeSlotSnap
	sByScope map[[16]byte][]memReadyPtrSlotSnap
	hByHash  map[coldqueue.PointerHash][]memPtrKeyVer
}

// ScanReadyPointersByScope returns live 's' entries for opts.ScopeL4 in
// ascending (MinAtMS, PointerHash) order within one read view, bounded by
// opts.Limit and opts.MaxPhysicalKeys.
func (m *MemColdIndex) ScanReadyPointersByScope(opts ColdReadyPtrListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdReadyPtrListResult, error) {
	if err := validateColdReadyPtrListOptions(&opts); err != nil {
		return ColdReadyPtrListResult{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdReadyPtrListResult{}, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 {
		return ColdReadyPtrListResult{}, nil
	}

	byKey := m.readyPtrs[opts.ScopeL4]
	if len(byKey) == 0 {
		return ColdReadyPtrListResult{}, nil
	}

	keys := make([]ColdReadyPtrKey, 0, len(byKey))
	resumingSlotAtEpoch := opts.HasCursor && opts.HasEpochCursor && opts.BeforeEpoch > 1
	for k := range byKey {
		if opts.HasCursor {
			cmp := compareReadyPtrSlot(k.MinAtMS, k.PointerHash, opts.AfterMinAtMS, opts.AfterPointerHash)
			if cmp < 0 {
				continue
			}
			if cmp == 0 && !resumingSlotAtEpoch {
				continue
			}
		}
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return compareReadyPtrSlot(keys[i].MinAtMS, keys[i].PointerHash, keys[j].MinAtMS, keys[j].PointerHash) < 0
	})

	var (
		res               ColdReadyPtrListResult
		curMinAtMS        int64
		curPtrHash        coldqueue.PointerHash
		hasCur            bool
		resolvedCur       bool
		lastExaminedEpoch uint64
		hasLastCompleted  bool
		lastCompMinAtMS   int64
		lastCompPtrHash   coldqueue.PointerHash
	)
	setNextCursor := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterMinAtMS = lastCompMinAtMS
			res.NextAfterPointerHash = lastCompPtrHash
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterMinAtMS = opts.AfterMinAtMS
			res.NextAfterPointerHash = opts.AfterPointerHash
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		}
	}

	for _, k := range keys {
		byEp := byKey[k]
		if len(byEp) == 0 {
			continue
		}
		filterBefore := resumingSlotAtEpoch && k.MinAtMS == opts.AfterMinAtMS && k.PointerHash == opts.AfterPointerHash
		epochs := make([]uint64, 0, len(byEp))
		for ep := range byEp {
			if filterBefore && ep >= opts.BeforeEpoch {
				continue
			}
			epochs = append(epochs, ep)
		}
		if len(epochs) == 0 {
			continue
		}
		sort.Slice(epochs, func(i, j int) bool { return epochs[i] > epochs[j] })

		if hasCur && (k.MinAtMS != curMinAtMS || k.PointerHash != curPtrHash) {
			hasLastCompleted = true
			lastCompMinAtMS = curMinAtMS
			lastCompPtrHash = curPtrHash
			hasCur = false
			resolvedCur = false
			lastExaminedEpoch = 0
		}

		for _, ep := range epochs {
			if res.PhysicalKeysExamined >= opts.MaxPhysicalKeys {
				res.HitPhysicalBudget = true
				res.HasMore = true
				if hasCur && !resolvedCur {
					if lastExaminedEpoch > 1 {
						res.HasNextCursor = true
						res.NextAfterMinAtMS = curMinAtMS
						res.NextAfterPointerHash = curPtrHash
						res.HasNextEpochCursor = true
						res.NextBeforeEpoch = lastExaminedEpoch
					} else {
						hasLastCompleted = true
						lastCompMinAtMS = curMinAtMS
						lastCompPtrHash = curPtrHash
						setNextCursor()
					}
				} else {
					setNextCursor()
				}
				return res, nil
			}
			res.PhysicalKeysExamined++
			if !hasCur || k.MinAtMS != curMinAtMS || k.PointerHash != curPtrHash {
				curMinAtMS = k.MinAtMS
				curPtrHash = k.PointerHash
				hasCur = true
				resolvedCur = false
				lastExaminedEpoch = 0
			}
			if resolvedCur {
				continue
			}
			lastExaminedEpoch = ep
			if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
				continue
			}
			ent := byEp[ep]
			resolvedCur = true
			if ent.deleted {
				hasLastCompleted = true
				lastCompMinAtMS = k.MinAtMS
				lastCompPtrHash = k.PointerHash
				continue
			}
			if len(res.Entries) == opts.Limit {
				res.HasMore = true
				setNextCursor()
				return res, nil
			}
			res.Entries = append(res.Entries, ColdReadyPtrEntry{
				ScopeL4:     k.ScopeL4,
				MinAtMS:     k.MinAtMS,
				PointerHash: k.PointerHash,
				ColdCount:   ent.coldCount,
				SpillEpoch:  ep,
			})
			hasLastCompleted = true
			lastCompMinAtMS = k.MinAtMS
			lastCompPtrHash = k.PointerHash
		}
	}
	return res, nil
}

func (m *MemColdIndex) buildReadyScanSnapshotLocked(opts *ColdReadyScanOptions) memReadyScanSnapshot {
	snap := memReadyScanSnapshot{
		sByScope: make(map[[16]byte][]memReadyPtrSlotSnap),
		hByHash:  make(map[coldqueue.PointerHash][]memPtrKeyVer),
	}
	addHash := func(ptrHash coldqueue.PointerHash) {
		if _, hSeen := snap.hByHash[ptrHash]; hSeen {
			return
		}
		if hByEp := m.ptrKeys[ptrHash]; len(hByEp) > 0 {
			hVers := make([]memPtrKeyVer, 0, len(hByEp))
			for ep, ent := range hByEp {
				hVers = append(hVers, memPtrKeyVer{epoch: ep, ent: ent})
			}
			sort.Slice(hVers, func(i, j int) bool { return hVers[i].epoch > hVers[j].epoch })
			snap.hByHash[ptrHash] = hVers
		} else {
			snap.hByHash[ptrHash] = nil
		}
	}
	addScope := func(scopeL4 [16]byte) {
		if _, seen := snap.sByScope[scopeL4]; seen {
			return
		}
		byKey := m.readyPtrs[scopeL4]
		sSlots := make([]memReadyPtrSlotSnap, 0, len(byKey))
		for sk, sByEp := range byKey {
			sVers := make([]memReadyPtrVer, 0, len(sByEp))
			for ep, ent := range sByEp {
				sVers = append(sVers, memReadyPtrVer{epoch: ep, ent: ent})
			}
			sort.Slice(sVers, func(i, j int) bool { return sVers[i].epoch > sVers[j].epoch })
			sSlots = append(sSlots, memReadyPtrSlotSnap{key: sk, versions: sVers})
			addHash(sk.PointerHash)
		}
		sort.Slice(sSlots, func(i, j int) bool {
			return compareReadyPtrSlot(sSlots[i].key.MinAtMS, sSlots[i].key.PointerHash, sSlots[j].key.MinAtMS, sSlots[j].key.PointerHash) < 0
		})
		snap.sByScope[scopeL4] = sSlots
	}

	if opts.HasCursor && opts.HasPtrCursor {
		if opts.SkipScope != nil {
			rk := ColdReadyScopeKey{MinAtMS: opts.AfterMinAtMS, ScopeL4: opts.AfterScopeL4}
			if byEp := m.readyScopes[rk]; len(byEp) > 0 {
				vers := make([]memReadyScopeVer, 0, len(byEp))
				for ep, ent := range byEp {
					vers = append(vers, memReadyScopeVer{epoch: ep, ent: ent})
				}
				sort.Slice(vers, func(i, j int) bool { return vers[i].epoch > vers[j].epoch })
				snap.resumedR = vers
			}
		}
		addScope(opts.AfterScopeL4)
		if opts.ResumeStage == ColdReadyScanStagePtrHash {
			addHash(opts.AfterPointerHash)
		}
	}

	if len(m.readyScopes) == 0 {
		return snap
	}

	resumingRAtEpoch := opts.HasCursor && !opts.HasPtrCursor && opts.ResumeStage == ColdReadyScanStageReadyScope && opts.BeforeEpoch > 1
	rKeys := make([]ColdReadyScopeKey, 0, len(m.readyScopes))
	for rk := range m.readyScopes {
		if opts.HasCursor {
			cmp := compareReadyScopeSlot(rk.MinAtMS, rk.ScopeL4, opts.AfterMinAtMS, opts.AfterScopeL4)
			if cmp < 0 {
				continue
			}
			if cmp == 0 && !resumingRAtEpoch {
				continue
			}
		}
		rKeys = append(rKeys, rk)
	}
	if len(rKeys) == 0 {
		return snap
	}
	sort.Slice(rKeys, func(i, j int) bool {
		return compareReadyScopeSlot(rKeys[i].MinAtMS, rKeys[i].ScopeL4, rKeys[j].MinAtMS, rKeys[j].ScopeL4) < 0
	})

	snap.rSlots = make([]memReadyScopeSlotSnap, 0, len(rKeys))
	for _, rk := range rKeys {
		byEp := m.readyScopes[rk]
		vers := make([]memReadyScopeVer, 0, len(byEp))
		for ep, ent := range byEp {
			vers = append(vers, memReadyScopeVer{epoch: ep, ent: ent})
		}
		sort.Slice(vers, func(i, j int) bool { return vers[i].epoch > vers[j].epoch })
		snap.rSlots = append(snap.rSlots, memReadyScopeSlotSnap{key: rk, versions: vers})
		addScope(rk.ScopeL4)
	}
	return snap
}

// ScanReadyCandidates snapshots 'r', 's', and 'h' atomically under m.mu,
// releases m.mu BEFORE scanning or invoking opts.SkipScope (so caller
// callbacks never run under lockrank.QueueColdIndex), and enforces both live
// and physical-key budgets matching PebbleColdIndex.
func (m *MemColdIndex) ScanReadyCandidates(opts ColdReadyScanOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdReadyScanResult, error) {
	if err := validateColdReadyScanOptions(&opts); err != nil {
		return ColdReadyScanResult{}, err
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ColdReadyScanResult{}, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 {
		m.mu.Unlock()
		return ColdReadyScanResult{Exhausted: true}, nil
	}
	snap := m.buildReadyScanSnapshotLocked(&opts)
	m.mu.Unlock()

	var res ColdReadyScanResult
	consumePhysicalKey := func() bool {
		if res.PhysicalKeysExamined >= opts.MaxPhysicalKeys {
			res.HitPhysicalBudget = true
			return false
		}
		res.PhysicalKeysExamined++
		return true
	}

	resolveHashBudgeted := func(ptrHash coldqueue.PointerHash, beforeEpoch uint64) (ptr queue.PointerKey, found bool, hitBudget bool, lastExaminedEpoch uint64) {
		startMaxEpoch := maxValidEpoch
		if beforeEpoch > 0 {
			if beforeEpoch <= 1 {
				return queue.PointerKey{}, false, false, 0
			}
			if beforeEpoch-1 < startMaxEpoch {
				startMaxEpoch = beforeEpoch - 1
			}
		}
		if startMaxEpoch == 0 {
			return queue.PointerKey{}, false, false, 0
		}
		hVers := snap.hByHash[ptrHash]
		for _, hv := range hVers {
			// Match Pebble SeekPrefixGE(..., startMaxEpoch): epochs > startMaxEpoch are skipped before inspection.
			if hv.epoch > startMaxEpoch {
				continue
			}
			if !consumePhysicalKey() {
				return queue.PointerKey{}, false, true, lastExaminedEpoch
			}
			lastExaminedEpoch = hv.epoch
			if !IsValidColdIdxEpoch(hv.epoch, maxValidEpoch, aborted) {
				continue
			}
			if hv.ent.deleted {
				return queue.PointerKey{}, false, false, hv.epoch
			}
			return hv.ent.ptr, true, false, hv.epoch
		}
		return queue.PointerKey{}, false, false, lastExaminedEpoch
	}

	var (
		hasCur           bool
		curMinAtMS       int64
		curScopeL4       [16]byte
		resolvedCur      bool
		lastRExaminedEp  uint64
		hasLastCompleted bool
		lastCompMinAtMS  int64
		lastCompScopeL4  [16]byte
		scopesAccepted   int
		stoppedEarly     bool
	)
	setCursorFromLastCompleted := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterMinAtMS = lastCompMinAtMS
			res.NextAfterScopeL4 = lastCompScopeL4
			res.HasNextPtrCursor = false
			res.NextAfterPtrMinAtMS = 0
			res.NextAfterPointerHash = coldqueue.PointerHash{}
			res.NextResumeStage = ColdReadyScanStageNone
			res.NextBeforeEpoch = 0
			res.NextResumeColdCount = 0
			res.NextResumeSpillEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterMinAtMS = opts.AfterMinAtMS
			res.NextAfterScopeL4 = opts.AfterScopeL4
			res.HasNextPtrCursor = opts.HasPtrCursor
			res.NextAfterPtrMinAtMS = opts.AfterPtrMinAtMS
			res.NextAfterPointerHash = opts.AfterPointerHash
			res.NextResumeStage = opts.ResumeStage
			res.NextBeforeEpoch = opts.BeforeEpoch
			res.NextResumeColdCount = opts.ResumeColdCount
			res.NextResumeSpillEpoch = opts.ResumeSpillEpoch
		}
	}

	scanScope := func(
		rMinAtMS int64,
		scopeL4 [16]byte,
		midScopeResume bool,
		resumeStage ColdReadyScanStage,
		resumePtrMinAtMS int64,
		resumePtrHash coldqueue.PointerHash,
		resumeBeforeEpoch uint64,
		resumeColdCount int64,
		resumeSpillEpoch uint64,
	) (bool, error) {
		var (
			scopePtrs         int
			hasLastSCompleted bool
			lastSCompMinAtMS  int64
			lastSCompPtrHash  coldqueue.PointerHash
		)

		if midScopeResume && resumeStage == ColdReadyScanStagePtrHash {
			if opts.HasCutoffMS && resumePtrMinAtMS > opts.CutoffMS {
				if !res.HasNextWakeAtMS || resumePtrMinAtMS < res.NextWakeAtMS {
					res.NextWakeAtMS = resumePtrMinAtMS
					res.HasNextWakeAtMS = true
				}
				return false, nil
			}
			ptrKey, hasHash, hHitBudget, lastHEp := resolveHashBudgeted(resumePtrHash, resumeBeforeEpoch)
			if hHitBudget {
				if lastHEp == 1 {
					return false, fmt.Errorf("%w: live ready pointer %x missing 'h' record", ErrColdIndexCorrupt, resumePtrHash)
				}
				nextBefore := resumeBeforeEpoch
				if lastHEp > 0 {
					nextBefore = lastHEp
				}
				res.HasNextCursor = true
				res.NextAfterMinAtMS = rMinAtMS
				res.NextAfterScopeL4 = scopeL4
				res.HasNextPtrCursor = true
				res.NextAfterPtrMinAtMS = resumePtrMinAtMS
				res.NextAfterPointerHash = resumePtrHash
				res.NextResumeStage = ColdReadyScanStagePtrHash
				res.NextBeforeEpoch = nextBefore
				res.NextResumeColdCount = resumeColdCount
				res.NextResumeSpillEpoch = resumeSpillEpoch
				return true, nil
			}
			if !hasHash {
				return false, fmt.Errorf("%w: live ready pointer %x missing 'h' record", ErrColdIndexCorrupt, resumePtrHash)
			}
			if ptrKey.Scope.L4 != scopeL4 || ptrKey.PointerHash() != resumePtrHash {
				return false, fmt.Errorf("%w: ready pointer %x mismatched 'h' record", ErrColdIndexCorrupt, resumePtrHash)
			}
			if opts.SkipScope != nil && opts.SkipScope(ptrKey.Scope) {
				return false, nil
			}
			res.Candidates = append(res.Candidates, ColdReadyCandidate{
				Pointer:     ptrKey,
				PointerHash: resumePtrHash,
				MinAtMS:     resumePtrMinAtMS,
				ColdCount:   resumeColdCount,
				SpillEpoch:  resumeSpillEpoch,
			})
			scopePtrs++
			hasLastSCompleted = true
			lastSCompMinAtMS = resumePtrMinAtMS
			lastSCompPtrHash = resumePtrHash
			if len(res.Candidates) >= opts.MaxTotalPointers {
				if scopePtrs < opts.MaxPointersPerScope {
					res.HasNextCursor = true
					res.NextAfterMinAtMS = rMinAtMS
					res.NextAfterScopeL4 = scopeL4
					res.HasNextPtrCursor = true
					res.NextAfterPtrMinAtMS = resumePtrMinAtMS
					res.NextAfterPointerHash = resumePtrHash
					res.NextResumeStage = ColdReadyScanStageNone
					return true, nil
				}
				return false, nil
			}
			if scopePtrs >= opts.MaxPointersPerScope {
				return false, nil
			}
			resumeStage = ColdReadyScanStageNone
			resumeBeforeEpoch = 0
		}

		resumingSAtEpoch := midScopeResume && resumeStage == ColdReadyScanStageReadyPtr && resumeBeforeEpoch > 1
		if midScopeResume && !resumingSAtEpoch {
			hasLastSCompleted = true
			lastSCompMinAtMS = resumePtrMinAtMS
			lastSCompPtrHash = resumePtrHash
		}

		var (
			curSMinAtMS     int64
			curSPtrHash     coldqueue.PointerHash
			hasSCur         bool
			resolvedSCur    bool
			lastSExaminedEp uint64
		)
		for _, sSlot := range snap.sByScope[scopeL4] {
			if len(sSlot.versions) == 0 {
				continue
			}
			sMinAtMS := sSlot.key.MinAtMS
			ptrHash := sSlot.key.PointerHash
			filterBeforeS := false
			if midScopeResume {
				cmp := compareReadyPtrSlot(sMinAtMS, ptrHash, resumePtrMinAtMS, resumePtrHash)
				if cmp < 0 {
					continue
				}
				if cmp == 0 {
					if !resumingSAtEpoch {
						continue
					}
					filterBeforeS = true
				}
			} else if sMinAtMS < rMinAtMS {
				// Match Pebble SeekPrefixGE(..., rMinAtMS): pre-scrub retired 's' tombstones < rMinAtMS are bypassed without consuming budget.
				continue
			}
			if opts.HasCutoffMS && sMinAtMS > opts.CutoffMS && res.HasNextWakeAtMS && res.NextWakeAtMS <= sMinAtMS {
				break
			}

			sVers := sSlot.versions
			if filterBeforeS {
				startIdx := len(sVers)
				for idx, sv := range sVers {
					if sv.epoch < resumeBeforeEpoch {
						startIdx = idx
						break
					}
				}
				if startIdx >= len(sVers) {
					continue
				}
				sVers = sVers[startIdx:]
			}

			if hasSCur && (sMinAtMS != curSMinAtMS || ptrHash != curSPtrHash) {
				hasLastSCompleted = true
				lastSCompMinAtMS = curSMinAtMS
				lastSCompPtrHash = curSPtrHash
				hasSCur = false
				resolvedSCur = false
				lastSExaminedEp = 0
			}

			stopS := false
			for _, sv := range sVers {
				if !consumePhysicalKey() {
					if hasSCur && !resolvedSCur {
						if lastSExaminedEp > 1 {
							res.HasNextCursor = true
							res.NextAfterMinAtMS = rMinAtMS
							res.NextAfterScopeL4 = scopeL4
							res.HasNextPtrCursor = true
							res.NextAfterPtrMinAtMS = curSMinAtMS
							res.NextAfterPointerHash = curSPtrHash
							res.NextResumeStage = ColdReadyScanStageReadyPtr
							res.NextBeforeEpoch = lastSExaminedEp
						} else {
							res.HasNextCursor = true
							res.NextAfterMinAtMS = rMinAtMS
							res.NextAfterScopeL4 = scopeL4
							res.HasNextPtrCursor = true
							res.NextAfterPtrMinAtMS = curSMinAtMS
							res.NextAfterPointerHash = curSPtrHash
							res.NextResumeStage = ColdReadyScanStageNone
						}
					} else if hasLastSCompleted {
						res.HasNextCursor = true
						res.NextAfterMinAtMS = rMinAtMS
						res.NextAfterScopeL4 = scopeL4
						res.HasNextPtrCursor = true
						res.NextAfterPtrMinAtMS = lastSCompMinAtMS
						res.NextAfterPointerHash = lastSCompPtrHash
						res.NextResumeStage = ColdReadyScanStageNone
					} else {
						res.HasNextCursor = true
						res.NextAfterMinAtMS = rMinAtMS
						res.NextAfterScopeL4 = scopeL4
						res.HasNextPtrCursor = true
						res.NextAfterPtrMinAtMS = sMinAtMS
						res.NextAfterPointerHash = ptrHash
						res.NextResumeStage = ColdReadyScanStageReadyPtr
						res.NextBeforeEpoch = math.MaxUint64
					}
					return true, nil
				}
				if !hasSCur || sMinAtMS != curSMinAtMS || ptrHash != curSPtrHash {
					curSMinAtMS = sMinAtMS
					curSPtrHash = ptrHash
					hasSCur = true
					resolvedSCur = false
					lastSExaminedEp = 0
				}
				if resolvedSCur {
					continue
				}
				lastSExaminedEp = sv.epoch
				if !IsValidColdIdxEpoch(sv.epoch, maxValidEpoch, aborted) {
					continue
				}
				resolvedSCur = true
				if sv.ent.deleted {
					hasLastSCompleted = true
					lastSCompMinAtMS = sMinAtMS
					lastSCompPtrHash = ptrHash
					continue
				}
				if opts.HasCutoffMS && sMinAtMS > opts.CutoffMS {
					if !res.HasNextWakeAtMS || sMinAtMS < res.NextWakeAtMS {
						res.NextWakeAtMS = sMinAtMS
						res.HasNextWakeAtMS = true
					}
					stopS = true
					break
				}
				ptrKey, hasHash, hHitBudget, lastHEp := resolveHashBudgeted(ptrHash, 0)
				if hHitBudget {
					if lastHEp == 1 {
						return false, fmt.Errorf("%w: live ready pointer %x missing 'h' record", ErrColdIndexCorrupt, ptrHash)
					}
					res.HasNextCursor = true
					res.NextAfterMinAtMS = rMinAtMS
					res.NextAfterScopeL4 = scopeL4
					res.HasNextPtrCursor = true
					res.NextAfterPtrMinAtMS = sMinAtMS
					res.NextAfterPointerHash = ptrHash
					res.NextResumeStage = ColdReadyScanStagePtrHash
					res.NextBeforeEpoch = lastHEp
					res.NextResumeColdCount = sv.ent.coldCount
					res.NextResumeSpillEpoch = sv.epoch
					return true, nil
				}
				if !hasHash {
					return false, fmt.Errorf("%w: live ready pointer %x missing 'h' record", ErrColdIndexCorrupt, ptrHash)
				}
				if ptrKey.Scope.L4 != scopeL4 || ptrKey.PointerHash() != ptrHash {
					return false, fmt.Errorf("%w: ready pointer %x mismatched 'h' record", ErrColdIndexCorrupt, ptrHash)
				}
				if midScopeResume && opts.SkipScope != nil && opts.SkipScope(ptrKey.Scope) {
					return false, nil
				}
				res.Candidates = append(res.Candidates, ColdReadyCandidate{
					Pointer:     ptrKey,
					PointerHash: ptrHash,
					MinAtMS:     sMinAtMS,
					ColdCount:   sv.ent.coldCount,
					SpillEpoch:  sv.epoch,
				})
				scopePtrs++
				hasLastSCompleted = true
				lastSCompMinAtMS = sMinAtMS
				lastSCompPtrHash = ptrHash
				if len(res.Candidates) >= opts.MaxTotalPointers {
					if scopePtrs < opts.MaxPointersPerScope {
						res.HasNextCursor = true
						res.NextAfterMinAtMS = rMinAtMS
						res.NextAfterScopeL4 = scopeL4
						res.HasNextPtrCursor = true
						res.NextAfterPtrMinAtMS = sMinAtMS
						res.NextAfterPointerHash = ptrHash
						res.NextResumeStage = ColdReadyScanStageNone
						return true, nil
					}
					stopS = true
					break
				}
				if scopePtrs >= opts.MaxPointersPerScope {
					stopS = true
					break
				}
			}
			if stopS {
				break
			}
		}
		return false, nil
	}

	if opts.HasCursor && opts.HasPtrCursor {
		resumedScopeSkipped := false
		if opts.SkipScope != nil && res.PhysicalKeysExamined+1 < opts.MaxPhysicalKeys {
			for _, rv := range snap.resumedR {
				if res.PhysicalKeysExamined+1 >= opts.MaxPhysicalKeys {
					break
				}
				if !consumePhysicalKey() {
					break
				}
				if !IsValidColdIdxEpoch(rv.epoch, maxValidEpoch, aborted) {
					continue
				}
				if !rv.ent.deleted && opts.SkipScope(rv.ent.scope) {
					resumedScopeSkipped = true
				}
				break
			}
		}
		if !resumedScopeSkipped {
			beforeCands := len(res.Candidates)
			early, scanErr := scanScope(
				opts.AfterMinAtMS,
				opts.AfterScopeL4,
				true,
				opts.ResumeStage,
				opts.AfterPtrMinAtMS,
				opts.AfterPointerHash,
				opts.BeforeEpoch,
				opts.ResumeColdCount,
				opts.ResumeSpillEpoch,
			)
			if scanErr != nil {
				return ColdReadyScanResult{}, scanErr
			}
			if early {
				return res, nil
			}
			if len(res.Candidates) > beforeCands {
				scopesAccepted++
			}
		}
		hasLastCompleted = true
		lastCompMinAtMS = opts.AfterMinAtMS
		lastCompScopeL4 = opts.AfterScopeL4
	}

	resumingRAtEpoch := opts.HasCursor && !opts.HasPtrCursor && opts.ResumeStage == ColdReadyScanStageReadyScope && opts.BeforeEpoch > 1
	for _, rSlot := range snap.rSlots {
		if len(rSlot.versions) == 0 {
			continue
		}
		rMinAtMS := rSlot.key.MinAtMS
		scopeL4 := rSlot.key.ScopeL4

		rVers := rSlot.versions
		if resumingRAtEpoch && rMinAtMS == opts.AfterMinAtMS && scopeL4 == opts.AfterScopeL4 {
			startIdx := len(rVers)
			for idx, rv := range rVers {
				if rv.epoch < opts.BeforeEpoch {
					startIdx = idx
					break
				}
			}
			if startIdx >= len(rVers) {
				continue
			}
			rVers = rVers[startIdx:]
		}

		if hasCur && (rMinAtMS != curMinAtMS || scopeL4 != curScopeL4) {
			hasLastCompleted = true
			lastCompMinAtMS = curMinAtMS
			lastCompScopeL4 = curScopeL4
			hasCur = false
			resolvedCur = false
			lastRExaminedEp = 0
		}

		for _, rv := range rVers {
			if !consumePhysicalKey() {
				if hasCur && !resolvedCur {
					if lastRExaminedEp > 1 {
						res.HasNextCursor = true
						res.NextAfterMinAtMS = curMinAtMS
						res.NextAfterScopeL4 = curScopeL4
						res.HasNextPtrCursor = false
						res.NextAfterPtrMinAtMS = 0
						res.NextAfterPointerHash = coldqueue.PointerHash{}
						res.NextResumeStage = ColdReadyScanStageReadyScope
						res.NextBeforeEpoch = lastRExaminedEp
					} else {
						hasLastCompleted = true
						lastCompMinAtMS = curMinAtMS
						lastCompScopeL4 = curScopeL4
						setCursorFromLastCompleted()
					}
				} else {
					setCursorFromLastCompleted()
				}
				stoppedEarly = true
				break
			}
			if !hasCur || rMinAtMS != curMinAtMS || scopeL4 != curScopeL4 {
				curMinAtMS = rMinAtMS
				curScopeL4 = scopeL4
				hasCur = true
				resolvedCur = false
				lastRExaminedEp = 0
			}
			if resolvedCur {
				continue
			}
			lastRExaminedEp = rv.epoch
			if !IsValidColdIdxEpoch(rv.epoch, maxValidEpoch, aborted) {
				continue
			}
			resolvedCur = true
			if rv.ent.deleted {
				hasLastCompleted = true
				lastCompMinAtMS = rMinAtMS
				lastCompScopeL4 = scopeL4
				continue
			}
			if opts.SkipScope != nil && opts.SkipScope(rv.ent.scope) {
				hasLastCompleted = true
				lastCompMinAtMS = rMinAtMS
				lastCompScopeL4 = scopeL4
				continue
			}
			if opts.HasCutoffMS && rMinAtMS > opts.CutoffMS {
				if !res.HasNextWakeAtMS || rMinAtMS < res.NextWakeAtMS {
					res.NextWakeAtMS = rMinAtMS
					res.HasNextWakeAtMS = true
				}
				res.Exhausted = true
				res.HasNextCursor = false
				res.HasNextPtrCursor = false
				stoppedEarly = true
				break
			}
			if scopesAccepted >= opts.MaxScopes || len(res.Candidates) >= opts.MaxTotalPointers {
				setCursorFromLastCompleted()
				stoppedEarly = true
				break
			}

			early, scanErr := scanScope(rMinAtMS, scopeL4, false, ColdReadyScanStageNone, 0, coldqueue.PointerHash{}, 0, 0, 0)
			if scanErr != nil {
				return ColdReadyScanResult{}, scanErr
			}
			if early {
				stoppedEarly = true
				break
			}
			scopesAccepted++
			hasLastCompleted = true
			lastCompMinAtMS = rMinAtMS
			lastCompScopeL4 = scopeL4
		}
		if stoppedEarly {
			break
		}
	}

	if !stoppedEarly {
		res.Exhausted = true
	}
	return res, nil
}

func (m *MemColdIndex) scrubV2PhasesLocked(
	ctx context.Context,
	nextPhase uint8,
	nextKey []byte,
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	resolvePtrInfo func(coldqueue.PointerHash) ColdIndexScrubPtrInfo,
	isDead func(ColdIndexEntry, ColdIndexScrubPtrInfo) bool,
	stats *ColdIndexScrubStats,
) (uint8, []byte, error) {
	// Phase 2: 'h'
	if nextPhase == coldIdxScrubPhaseHash && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		var hashes []coldqueue.PointerHash
		var keyBuf [1 + 16]byte
		keyBuf[0] = coldIdxPrefixHash
		for h := range m.ptrKeys {
			if len(nextKey) > 0 {
				copy(keyBuf[1:17], h[:])
				if bytes.Compare(keyBuf[:], nextKey) < 0 {
					continue
				}
			}
			hashes = append(hashes, h)
		}
		sort.Slice(hashes, func(i, j int) bool { return hashes[i].Compare(hashes[j]) < 0 })

		hitBudget := false
		for i, h := range hashes {
			if err := ctx.Err(); err != nil {
				return nextPhase, nextKey, err
			}
			byEp := m.ptrKeys[h]
			epochs := make([]uint64, 0, len(byEp))
			for ep := range byEp {
				epochs = append(epochs, ep)
			}
			sort.Slice(epochs, func(a, b int) bool { return epochs[a] > epochs[b] })
			sawValid := false
			for _, ep := range epochs {
				stats.Scanned++
				if ep > maxEpoch {
					continue
				}
				if IsEpochAborted(ep, aborted) {
					delete(byEp, ep)
					stats.Deleted++
					continue
				}
				if sawValid {
					delete(byEp, ep)
					stats.Deleted++
					continue
				}
				sawValid = true
				if byEp[ep].deleted {
					delete(byEp, ep)
					stats.Deleted++
				}
			}
			if len(byEp) == 0 {
				delete(m.ptrKeys, h)
			}
			if stats.Scanned >= maxKeys {
				if i+1 < len(hashes) {
					nk := make([]byte, 1+16)
					nk[0] = coldIdxPrefixHash
					copy(nk[1:17], hashes[i+1][:])
					nextKey = nk
					hitBudget = true
				}
				break
			}
		}
		if !hitBudget {
			nextPhase = coldIdxScrubPhasePtr
			nextKey = nil
		}
	}

	// Phase 3: 'p'
	if nextPhase == coldIdxScrubPhasePtr && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		var refs []ColdPointerKeyRef
		var keyBuf [1 + 16 + 16]byte
		keyBuf[0] = coldIdxPrefixPtr
		for scopeL4, byPtr := range m.ptrMetas {
			for h := range byPtr {
				if len(nextKey) > 0 {
					copy(keyBuf[1:17], scopeL4[:])
					copy(keyBuf[17:33], h[:])
					if bytes.Compare(keyBuf[:], nextKey) < 0 {
						continue
					}
				}
				refs = append(refs, ColdPointerKeyRef{ScopeL4: scopeL4, PointerHash: h})
			}
		}
		sort.Slice(refs, func(i, j int) bool {
			if c := bytes.Compare(refs[i].ScopeL4[:], refs[j].ScopeL4[:]); c != 0 {
				return c < 0
			}
			return refs[i].PointerHash.Compare(refs[j].PointerHash) < 0
		})

		hitBudget := false
		for i, ref := range refs {
			if err := ctx.Err(); err != nil {
				return nextPhase, nextKey, err
			}
			byPtr := m.ptrMetas[ref.ScopeL4]
			byEp := byPtr[ref.PointerHash]
			epochs := make([]uint64, 0, len(byEp))
			for ep := range byEp {
				epochs = append(epochs, ep)
			}
			sort.Slice(epochs, func(a, b int) bool { return epochs[a] > epochs[b] })
			sawValid := false
			for _, ep := range epochs {
				stats.Scanned++
				if ep > maxEpoch {
					continue
				}
				if IsEpochAborted(ep, aborted) {
					delete(byEp, ep)
					stats.Deleted++
					continue
				}
				if sawValid {
					delete(byEp, ep)
					stats.Deleted++
					continue
				}
				sawValid = true
				if byEp[ep].deleted {
					delete(byEp, ep)
					stats.Deleted++
				}
			}
			if len(byEp) == 0 {
				delete(byPtr, ref.PointerHash)
				if len(byPtr) == 0 {
					delete(m.ptrMetas, ref.ScopeL4)
				}
			}
			if stats.Scanned >= maxKeys {
				if i+1 < len(refs) {
					nk := make([]byte, 1+16+16)
					nk[0] = coldIdxPrefixPtr
					copy(nk[1:17], refs[i+1].ScopeL4[:])
					copy(nk[17:33], refs[i+1].PointerHash[:])
					nextKey = nk
					hitBudget = true
				}
				break
			}
		}
		if !hitBudget {
			nextPhase = coldIdxScrubPhaseQueue
			nextKey = nil
		}
	}

	// Phase 4: 'q'
	if nextPhase == coldIdxScrubPhaseQueue && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		var slots []shallowSlotKey
		var keyBuf [42]byte
		keyBuf[0] = coldIdxPrefixQueue
		for sk := range m.shallow {
			if len(nextKey) > 0 {
				copy(keyBuf[1:17], sk.PointerHash[:])
				keyBuf[17] = byte(sk.Lane)
				encodeOrderInt64(keyBuf[18:26], sk.AtMS)
				copy(keyBuf[26:42], sk.ItemIDHash[:])
				if bytes.Compare(keyBuf[:], nextKey) < 0 {
					continue
				}
			}
			slots = append(slots, sk)
		}
		sort.Slice(slots, func(i, j int) bool {
			if c := slots[i].PointerHash.Compare(slots[j].PointerHash); c != 0 {
				return c < 0
			}
			if slots[i].Lane != slots[j].Lane {
				return slots[i].Lane < slots[j].Lane
			}
			if slots[i].AtMS != slots[j].AtMS {
				return slots[i].AtMS < slots[j].AtMS
			}
			return slots[i].ItemIDHash.Less(slots[j].ItemIDHash)
		})

		hitBudget := false
		for i, sk := range slots {
			if err := ctx.Err(); err != nil {
				return nextPhase, nextKey, err
			}
			byEp := m.shallow[sk]
			epochs := make([]uint64, 0, len(byEp))
			for ep := range byEp {
				epochs = append(epochs, ep)
			}
			sort.Slice(epochs, func(a, b int) bool { return epochs[a] > epochs[b] })
			var deleteAll bool
			var maxDeletedMut uint64
			sawLive := false
			var maxSeenLiveMut uint64
			for _, ep := range epochs {
				stats.Scanned++
				if ep > maxEpoch {
					continue
				}
				if IsEpochAborted(ep, aborted) {
					delete(byEp, ep)
					stats.Deleted++
					continue
				}
				ent := byEp[ep]
				if ent.deleted {
					if ent.delMaxMut == 0 {
						deleteAll = true
					} else if ent.delMaxMut > maxDeletedMut {
						maxDeletedMut = ent.delMaxMut
					}
					delete(byEp, ep)
					stats.Deleted++
					continue
				}
				effMut := effectiveColdItemMutLSN(ent.item.Item.EnqueueLSN, ent.item.Item.LastMutLSN)
				masked := deleteAll || (maxDeletedMut > 0 && effMut <= maxDeletedMut)
				shadowed := sawLive && effMut <= maxSeenLiveMut
				if masked || shadowed {
					delete(byEp, ep)
					stats.Deleted++
					continue
				}
				// Record highest seen live effectiveMutLSN unconditionally so older
				// shadowed versions (effMut <= maxSeenLiveMut) are never resurrected
				// if isDead kills this version, while strictly higher older effMut
				// versions that a later finite fence could expose are preserved.
				if !sawLive || effMut > maxSeenLiveMut {
					maxSeenLiveMut = effMut
				}
				sawLive = true
				if isDead != nil {
					pInfo := resolvePtrInfo(ent.item.Item.PointerHash)
					pInfo.IsShallowQueue = true
					if isDead(ColdIndexEntry{
						ItemIDHash:  ent.item.Item.ItemIDHash,
						GroupID:     ent.item.Item.GroupID,
						PointerHash: ent.item.Item.PointerHash,
						AtMS:        ent.item.Item.AtMS,
						EnqueueLSN:  ent.item.Item.EnqueueLSN,
						MutLSN:      effMut,
						SpillEpoch:  ep,
						ItemID:      ent.item.Item.ItemID,
					}, pInfo) {
						delete(byEp, ep)
						stats.Deleted++
						continue
					}
				}
			}
			if len(byEp) == 0 {
				delete(m.shallow, sk)
			}
			if stats.Scanned >= maxKeys {
				if i+1 < len(slots) {
					nk := make([]byte, 42)
					nk[0] = coldIdxPrefixQueue
					copy(nk[1:17], slots[i+1].PointerHash[:])
					nk[17] = byte(slots[i+1].Lane)
					encodeOrderInt64(nk[18:26], slots[i+1].AtMS)
					copy(nk[26:42], slots[i+1].ItemIDHash[:])
					nextKey = nk
					hitBudget = true
				}
				break
			}
		}
		if !hitBudget {
			nextPhase = coldIdxScrubPhaseReadyPtr
			nextKey = nil
		}
	}

	// Ready pointers ('s')
	if nextPhase == coldIdxScrubPhaseReadyPtr && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		var keys []ColdReadyPtrKey
		var keyBuf [1 + 16 + 8 + 16]byte
		keyBuf[0] = coldIdxPrefixReadyPtr
		for scopeL4, byKey := range m.readyPtrs {
			for k := range byKey {
				if len(nextKey) > 0 {
					copy(keyBuf[1:17], scopeL4[:])
					encodeOrderInt64(keyBuf[17:25], k.MinAtMS)
					copy(keyBuf[25:41], k.PointerHash[:])
					if bytes.Compare(keyBuf[:], nextKey) < 0 {
						continue
					}
				}
				keys = append(keys, k)
			}
		}
		sort.Slice(keys, func(i, j int) bool {
			if c := bytes.Compare(keys[i].ScopeL4[:], keys[j].ScopeL4[:]); c != 0 {
				return c < 0
			}
			return compareReadyPtrSlot(keys[i].MinAtMS, keys[i].PointerHash, keys[j].MinAtMS, keys[j].PointerHash) < 0
		})

		hitBudget := false
		for i, k := range keys {
			if err := ctx.Err(); err != nil {
				return nextPhase, nextKey, err
			}
			byKey := m.readyPtrs[k.ScopeL4]
			byEp := byKey[k]
			epochs := make([]uint64, 0, len(byEp))
			for ep := range byEp {
				epochs = append(epochs, ep)
			}
			sort.Slice(epochs, func(a, b int) bool { return epochs[a] > epochs[b] })
			sawValid := false
			for _, ep := range epochs {
				stats.Scanned++
				if ep > maxEpoch {
					continue
				}
				if IsEpochAborted(ep, aborted) {
					delete(byEp, ep)
					stats.Deleted++
					continue
				}
				if sawValid {
					delete(byEp, ep)
					stats.Deleted++
					continue
				}
				sawValid = true
				if byEp[ep].deleted {
					delete(byEp, ep)
					stats.Deleted++
				}
			}
			if len(byEp) == 0 {
				delete(byKey, k)
				if len(byKey) == 0 {
					delete(m.readyPtrs, k.ScopeL4)
				}
			}
			if stats.Scanned >= maxKeys {
				if i+1 < len(keys) {
					nk := make([]byte, 1+16+8+16)
					nk[0] = coldIdxPrefixReadyPtr
					copy(nk[1:17], keys[i+1].ScopeL4[:])
					encodeOrderInt64(nk[17:25], keys[i+1].MinAtMS)
					copy(nk[25:41], keys[i+1].PointerHash[:])
					nextKey = nk
					hitBudget = true
				}
				break
			}
		}
		if !hitBudget {
			nextPhase = coldIdxScrubPhaseReadyScope
			nextKey = nil
		}
	}

	// Ready scope heads ('r')
	if nextPhase == coldIdxScrubPhaseReadyScope && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		var keys []ColdReadyScopeKey
		var keyBuf [1 + 8 + 16]byte
		keyBuf[0] = coldIdxPrefixReadyScope
		for k := range m.readyScopes {
			if len(nextKey) > 0 {
				encodeOrderInt64(keyBuf[1:9], k.MinAtMS)
				copy(keyBuf[9:25], k.ScopeL4[:])
				if bytes.Compare(keyBuf[:], nextKey) < 0 {
					continue
				}
			}
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			return compareReadyScopeSlot(keys[i].MinAtMS, keys[i].ScopeL4, keys[j].MinAtMS, keys[j].ScopeL4) < 0
		})

		hitBudget := false
		for i, k := range keys {
			if err := ctx.Err(); err != nil {
				return nextPhase, nextKey, err
			}
			byEp := m.readyScopes[k]
			epochs := make([]uint64, 0, len(byEp))
			for ep := range byEp {
				epochs = append(epochs, ep)
			}
			sort.Slice(epochs, func(a, b int) bool { return epochs[a] > epochs[b] })
			sawValid := false
			for _, ep := range epochs {
				stats.Scanned++
				if ep > maxEpoch {
					continue
				}
				if IsEpochAborted(ep, aborted) {
					delete(byEp, ep)
					stats.Deleted++
					continue
				}
				if sawValid {
					delete(byEp, ep)
					stats.Deleted++
					continue
				}
				sawValid = true
				if byEp[ep].deleted {
					delete(byEp, ep)
					stats.Deleted++
				}
			}
			if len(byEp) == 0 {
				delete(m.readyScopes, k)
			}
			if stats.Scanned >= maxKeys {
				if i+1 < len(keys) {
					nk := make([]byte, 1+8+16)
					nk[0] = coldIdxPrefixReadyScope
					encodeOrderInt64(nk[1:9], keys[i+1].MinAtMS)
					copy(nk[9:25], keys[i+1].ScopeL4[:])
					nextKey = nk
					hitBudget = true
				}
				break
			}
		}
		if !hitBudget {
			nextPhase = coldIdxScrubPhaseCutBinding
			nextKey = nil
		}
	}

	// Checkpoint cut bindings ('b')
	if nextPhase == coldIdxScrubPhaseCutBinding && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		var epochs []uint64
		var keyBuf [coldIdxCutBindingKeyLen]byte
		for ep := range m.cutBindings {
			if len(nextKey) > 0 {
				encodeColdIdxCutBindingKey(&keyBuf, ep)
				if bytes.Compare(keyBuf[:], nextKey) < 0 {
					continue
				}
			}
			epochs = append(epochs, ep)
		}
		sort.Slice(epochs, func(i, j int) bool { return epochs[i] > epochs[j] })

		hitBudget := false
		for i, ep := range epochs {
			if err := ctx.Err(); err != nil {
				return nextPhase, nextKey, err
			}
			stats.Scanned++
			if ep < maxEpoch {
				delete(m.cutBindings, ep)
				stats.Deleted++
			}
			if stats.Scanned >= maxKeys {
				if i+1 < len(epochs) {
					nk := make([]byte, coldIdxCutBindingKeyLen)
					encodeColdIdxCutBindingKey((*[coldIdxCutBindingKeyLen]byte)(nk), epochs[i+1])
					nextKey = nk
					hitBudget = true
				}
				break
			}
		}
		if !hitBudget {
			nextPhase = coldIdxScrubPhaseDone
			nextKey = nil
			stats.Done = true
		}
	}

	return nextPhase, nextKey, nil
}

func (m *MemColdIndex) appendSnapshotV2SectionsLocked(buf []byte, snapVer uint8) []byte {
	buf = binary.LittleEndian.AppendUint64(buf, m.scrubSealedEpoch)

	// 1. 'h' records
	type hashRec struct {
		h     coldqueue.PointerHash
		epoch uint64
		ent   memPtrKeyEntry
	}
	var hRecs []hashRec
	for h, byEp := range m.ptrKeys {
		for ep, ent := range byEp {
			hRecs = append(hRecs, hashRec{h: h, epoch: ep, ent: ent})
		}
	}
	sort.Slice(hRecs, func(i, j int) bool {
		if c := hRecs[i].h.Compare(hRecs[j].h); c != 0 {
			return c < 0
		}
		return hRecs[i].epoch > hRecs[j].epoch
	})
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(hRecs)))
	var hVal [coldIdxHashLiveValLen]byte
	for i := range hRecs {
		r := &hRecs[i]
		buf = append(buf, r.h[:]...)
		buf = binary.LittleEndian.AppendUint64(buf, r.epoch)
		v := encodeColdIdxHashVal(&hVal, r.ent.ptr, r.ent.deleted)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(v)))
		buf = append(buf, v...)
	}

	// 2. 'p' records
	type ptrRec struct {
		scopeL4 [16]byte
		h       coldqueue.PointerHash
		epoch   uint64
		meta    ColdPointerMeta
	}
	var pRecs []ptrRec
	for scopeL4, byPtr := range m.ptrMetas {
		for h, byEp := range byPtr {
			for ep, meta := range byEp {
				pRecs = append(pRecs, ptrRec{scopeL4: scopeL4, h: h, epoch: ep, meta: meta})
			}
		}
	}
	sort.Slice(pRecs, func(i, j int) bool {
		if c := bytes.Compare(pRecs[i].scopeL4[:], pRecs[j].scopeL4[:]); c != 0 {
			return c < 0
		}
		if c := pRecs[i].h.Compare(pRecs[j].h); c != 0 {
			return c < 0
		}
		return pRecs[i].epoch > pRecs[j].epoch
	})
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(pRecs)))
	var pVal [coldIdxPtrLiveValLen]byte
	for i := range pRecs {
		r := &pRecs[i]
		buf = append(buf, r.scopeL4[:]...)
		buf = append(buf, r.h[:]...)
		buf = binary.LittleEndian.AppendUint64(buf, r.epoch)
		v := encodeColdIdxPtrVal(&pVal, &r.meta)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(v)))
		buf = append(buf, v...)
	}

	// 3. 'q' records
	type qRec struct {
		sk    shallowSlotKey
		epoch uint64
		ent   memShallowEntry
	}
	var qRecs []qRec
	for sk, byEp := range m.shallow {
		for ep, ent := range byEp {
			qRecs = append(qRecs, qRec{sk: sk, epoch: ep, ent: ent})
		}
	}
	sort.Slice(qRecs, func(i, j int) bool {
		if c := qRecs[i].sk.PointerHash.Compare(qRecs[j].sk.PointerHash); c != 0 {
			return c < 0
		}
		if qRecs[i].sk.Lane != qRecs[j].sk.Lane {
			return qRecs[i].sk.Lane < qRecs[j].sk.Lane
		}
		if qRecs[i].sk.AtMS != qRecs[j].sk.AtMS {
			return qRecs[i].sk.AtMS < qRecs[j].sk.AtMS
		}
		if c := qRecs[i].sk.ItemIDHash.Compare(qRecs[j].sk.ItemIDHash); c != 0 {
			return c < 0
		}
		return qRecs[i].epoch > qRecs[j].epoch
	})
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(qRecs)))
	var qDel [coldIdxQueueDelValLen]byte
	var qLive []byte
	for i := range qRecs {
		r := &qRecs[i]
		buf = append(buf, r.sk.PointerHash[:]...)
		buf = append(buf, byte(r.sk.Lane))
		buf = binary.LittleEndian.AppendUint64(buf, uint64(r.sk.AtMS))
		buf = append(buf, r.sk.ItemIDHash[:]...)
		buf = binary.LittleEndian.AppendUint64(buf, r.epoch)
		var v []byte
		if r.ent.deleted {
			v = encodeColdIdxQueueDeleteVal(&qDel, r.ent.delMaxMut)
		} else {
			qLive = encodeColdIdxQueueLiveVal(qLive, &r.ent.item.Item)
			v = qLive
		}
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(v)))
		buf = append(buf, v...)
	}

	// 4. 'b' checkpoint cut bindings: optional in v2/v3 when empty (preserving
	//    v2 fixtures byte-for-byte); always written (count may be 0) in v4+.
	if snapVer >= memColdIndexSnapVersionV4 || len(m.cutBindings) > 0 {
		epochs := make([]uint64, 0, len(m.cutBindings))
		for ep := range m.cutBindings {
			epochs = append(epochs, ep)
		}
		sort.Slice(epochs, func(i, j int) bool { return epochs[i] < epochs[j] })
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(epochs)))
		var bVal [coldIdxCutBindingValLen]byte
		for _, ep := range epochs {
			buf = binary.LittleEndian.AppendUint64(buf, ep)
			encodeColdIdxCutBindingVal(&bVal, m.cutBindings[ep])
			if snapVer >= memColdIndexSnapVersionV3 {
				buf = binary.LittleEndian.AppendUint32(buf, uint32(len(bVal)))
			}
			buf = append(buf, bVal[:]...)
		}
	}

	// 5 & 6. 's' (per-scope ready pointers) and 'r' (per-L4 ready scope heads) in v4+.
	if snapVer >= memColdIndexSnapVersionV4 {
		type sRec struct {
			key   ColdReadyPtrKey
			epoch uint64
			ent   memReadyPtrEntry
		}
		var sRecs []sRec
		for _, byKey := range m.readyPtrs {
			for k, byEp := range byKey {
				for ep, ent := range byEp {
					sRecs = append(sRecs, sRec{key: k, epoch: ep, ent: ent})
				}
			}
		}
		sort.Slice(sRecs, func(i, j int) bool {
			if c := bytes.Compare(sRecs[i].key.ScopeL4[:], sRecs[j].key.ScopeL4[:]); c != 0 {
				return c < 0
			}
			if c := compareReadyPtrSlot(sRecs[i].key.MinAtMS, sRecs[i].key.PointerHash, sRecs[j].key.MinAtMS, sRecs[j].key.PointerHash); c != 0 {
				return c < 0
			}
			return sRecs[i].epoch > sRecs[j].epoch
		})
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(sRecs)))
		var sVal [coldIdxReadyPtrLiveValLen]byte
		for i := range sRecs {
			r := &sRecs[i]
			buf = append(buf, r.key.ScopeL4[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, uint64(r.key.MinAtMS))
			buf = append(buf, r.key.PointerHash[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, r.epoch)
			v := encodeColdIdxReadyPtrVal(&sVal, r.ent.coldCount, r.ent.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(v)))
			buf = append(buf, v...)
		}

		type rRec struct {
			key   ColdReadyScopeKey
			epoch uint64
			ent   memReadyScopeEntry
		}
		var rRecs []rRec
		for k, byEp := range m.readyScopes {
			for ep, ent := range byEp {
				rRecs = append(rRecs, rRec{key: k, epoch: ep, ent: ent})
			}
		}
		sort.Slice(rRecs, func(i, j int) bool {
			if c := compareReadyScopeSlot(rRecs[i].key.MinAtMS, rRecs[i].key.ScopeL4, rRecs[j].key.MinAtMS, rRecs[j].key.ScopeL4); c != 0 {
				return c < 0
			}
			return rRecs[i].epoch > rRecs[j].epoch
		})
		buf = binary.LittleEndian.AppendUint32(buf, uint32(len(rRecs)))
		var rVal [coldIdxReadyScopeLiveValLen]byte
		for i := range rRecs {
			r := &rRecs[i]
			buf = binary.LittleEndian.AppendUint64(buf, uint64(r.key.MinAtMS))
			buf = append(buf, r.key.ScopeL4[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, r.epoch)
			v := encodeColdIdxReadyScopeVal(&rVal, r.ent.scope, r.ent.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(v)))
			buf = append(buf, v...)
		}
	}
	return buf
}

func decodeMemSnapshotV2Sections(
	payload []byte,
	off int,
	ver uint8,
	ptrKeys map[coldqueue.PointerHash]map[uint64]memPtrKeyEntry,
	ptrMetas map[[16]byte]map[coldqueue.PointerHash]map[uint64]ColdPointerMeta,
	shallow map[shallowSlotKey]map[uint64]memShallowEntry,
	readyPtrs map[[16]byte]map[ColdReadyPtrKey]map[uint64]memReadyPtrEntry,
	readyScopes map[ColdReadyScopeKey]map[uint64]memReadyScopeEntry,
	cutBindings map[uint64]ColdCheckpointCutBinding,
) (int, uint64, error) {
	if len(payload)-off < 8 {
		return 0, 0, fmt.Errorf("%w: truncated scrubSealedEpoch", ErrColdIndexCorrupt)
	}
	scrubSealed := binary.LittleEndian.Uint64(payload[off : off+8])
	off += 8

	// 1. 'h'
	if len(payload)-off < 4 {
		return 0, 0, fmt.Errorf("%w: truncated hash count", ErrColdIndexCorrupt)
	}
	hCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range hCount {
		if len(payload)-off < 16+8+4 {
			return 0, 0, fmt.Errorf("%w: truncated hash record header", ErrColdIndexCorrupt)
		}
		var h coldqueue.PointerHash
		copy(h[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, 0, fmt.Errorf("%w: truncated hash record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		ptr, isDel, err := decodeColdIdxHashVal(payload[off : off+vLen])
		if err != nil {
			return 0, 0, err
		}
		off += vLen
		byEp := ptrKeys[h]
		if byEp == nil {
			byEp = make(map[uint64]memPtrKeyEntry)
			ptrKeys[h] = byEp
		}
		byEp[ep] = memPtrKeyEntry{ptr: ptr, deleted: isDel}
	}

	// 2. 'p'
	if len(payload)-off < 4 {
		return 0, 0, fmt.Errorf("%w: truncated ptr meta count", ErrColdIndexCorrupt)
	}
	pCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range pCount {
		if len(payload)-off < 16+16+8+4 {
			return 0, 0, fmt.Errorf("%w: truncated ptr meta record header", ErrColdIndexCorrupt)
		}
		var scopeL4 [16]byte
		copy(scopeL4[:], payload[off:off+16])
		off += 16
		var h coldqueue.PointerHash
		copy(h[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, 0, fmt.Errorf("%w: truncated ptr meta record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		meta, err := decodeColdIdxPtrVal(h, ep, payload[off:off+vLen])
		if err != nil {
			return 0, 0, err
		}
		off += vLen
		byPtr := ptrMetas[scopeL4]
		if byPtr == nil {
			byPtr = make(map[coldqueue.PointerHash]map[uint64]ColdPointerMeta)
			ptrMetas[scopeL4] = byPtr
		}
		byEp := byPtr[h]
		if byEp == nil {
			byEp = make(map[uint64]ColdPointerMeta)
			byPtr[h] = byEp
		}
		byEp[ep] = meta
	}

	// 3. 'q'
	if len(payload)-off < 4 {
		return 0, 0, fmt.Errorf("%w: truncated shallow FIFO count", ErrColdIndexCorrupt)
	}
	qCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range qCount {
		if len(payload)-off < 16+1+8+16+8+4 {
			return 0, 0, fmt.Errorf("%w: truncated shallow FIFO record header", ErrColdIndexCorrupt)
		}
		var sk shallowSlotKey
		copy(sk.PointerHash[:], payload[off:off+16])
		off += 16
		sk.Lane = coldqueue.LaneID(payload[off])
		off++
		if err := validateShallowLane(sk.Lane); err != nil {
			return 0, 0, fmt.Errorf("%w: invalid lane in shallow FIFO snapshot", ErrColdIndexCorrupt)
		}
		sk.AtMS = int64(binary.LittleEndian.Uint64(payload[off : off+8]))
		off += 8
		copy(sk.ItemIDHash[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, 0, fmt.Errorf("%w: truncated shallow FIFO record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		qItem, delMaxMut, isDel, err := decodeColdIdxQueueVal(sk.PointerHash, sk.Lane, sk.AtMS, sk.ItemIDHash, ep, payload[off:off+vLen])
		if err != nil {
			return 0, 0, err
		}
		off += vLen
		byEp := shallow[sk]
		if byEp == nil {
			byEp = make(map[uint64]memShallowEntry)
			shallow[sk] = byEp
		}
		byEp[ep] = memShallowEntry{
			item:      qItem,
			delMaxMut: delMaxMut,
			deleted:   isDel,
		}
	}

	// 4. 'b' checkpoint cut bindings (mandatory in v4+, optional in v2/v3).
	if ver >= memColdIndexSnapVersionV4 || off < len(payload) {
		if len(payload)-off < 4 {
			return 0, 0, fmt.Errorf("%w: truncated checkpoint cut binding count", ErrColdIndexCorrupt)
		}
		bCount := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if ver >= memColdIndexSnapVersionV3 {
			for range bCount {
				if len(payload)-off < 8+4 {
					return 0, 0, fmt.Errorf("%w: truncated checkpoint cut binding record header", ErrColdIndexCorrupt)
				}
				ep := binary.LittleEndian.Uint64(payload[off : off+8])
				off += 8
				vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
				off += 4
				if uint64(vLenU) > uint64(len(payload)-off) {
					return 0, 0, fmt.Errorf("%w: truncated checkpoint cut binding record value", ErrColdIndexCorrupt)
				}
				vLen := int(vLenU)
				b, err := decodeColdIdxCutBindingVal(ep, payload[off:off+vLen])
				if err != nil {
					return 0, 0, err
				}
				off += vLen
				cutBindings[ep] = b
			}
		} else if bCount > 0 {
			rem := uint64(len(payload) - off)
			var valLen int
			switch rem {
			case uint64(bCount) * (8 + coldIdxCutBindingValLenV1):
				valLen = coldIdxCutBindingValLenV1
			case uint64(bCount) * (8 + coldIdxCutBindingValLenV2):
				valLen = coldIdxCutBindingValLenV2
			default:
				return 0, 0, fmt.Errorf("%w: truncated checkpoint cut binding record", ErrColdIndexCorrupt)
			}
			for range bCount {
				ep := binary.LittleEndian.Uint64(payload[off : off+8])
				off += 8
				b, err := decodeColdIdxCutBindingVal(ep, payload[off:off+valLen])
				if err != nil {
					return 0, 0, err
				}
				off += valLen
				cutBindings[ep] = b
			}
		}
	}

	// 5 & 6. 's' and 'r' sections in v4+.
	if ver >= memColdIndexSnapVersionV4 {
		if len(payload)-off < 4 {
			return 0, 0, fmt.Errorf("%w: truncated ready pointer count", ErrColdIndexCorrupt)
		}
		sCount := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		for range sCount {
			if len(payload)-off < 16+8+16+8+4 {
				return 0, 0, fmt.Errorf("%w: truncated ready pointer record header", ErrColdIndexCorrupt)
			}
			var k ColdReadyPtrKey
			copy(k.ScopeL4[:], payload[off:off+16])
			off += 16
			k.MinAtMS = int64(binary.LittleEndian.Uint64(payload[off : off+8]))
			off += 8
			copy(k.PointerHash[:], payload[off:off+16])
			off += 16
			ep := binary.LittleEndian.Uint64(payload[off : off+8])
			off += 8
			vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
			off += 4
			if uint64(vLenU) > uint64(len(payload)-off) {
				return 0, 0, fmt.Errorf("%w: truncated ready pointer record value", ErrColdIndexCorrupt)
			}
			vLen := int(vLenU)
			coldCount, isDel, err := decodeColdIdxReadyPtrVal(payload[off : off+vLen])
			if err != nil {
				return 0, 0, err
			}
			off += vLen
			byKey := readyPtrs[k.ScopeL4]
			if byKey == nil {
				byKey = make(map[ColdReadyPtrKey]map[uint64]memReadyPtrEntry)
				readyPtrs[k.ScopeL4] = byKey
			}
			byEp := byKey[k]
			if byEp == nil {
				byEp = make(map[uint64]memReadyPtrEntry)
				byKey[k] = byEp
			}
			byEp[ep] = memReadyPtrEntry{coldCount: coldCount, deleted: isDel}
		}

		if len(payload)-off < 4 {
			return 0, 0, fmt.Errorf("%w: truncated ready scope count", ErrColdIndexCorrupt)
		}
		rCount := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		for range rCount {
			if len(payload)-off < 8+16+8+4 {
				return 0, 0, fmt.Errorf("%w: truncated ready scope record header", ErrColdIndexCorrupt)
			}
			var k ColdReadyScopeKey
			k.MinAtMS = int64(binary.LittleEndian.Uint64(payload[off : off+8]))
			off += 8
			copy(k.ScopeL4[:], payload[off:off+16])
			off += 16
			ep := binary.LittleEndian.Uint64(payload[off : off+8])
			off += 8
			vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
			off += 4
			if uint64(vLenU) > uint64(len(payload)-off) {
				return 0, 0, fmt.Errorf("%w: truncated ready scope record value", ErrColdIndexCorrupt)
			}
			vLen := int(vLenU)
			scope, isDel, err := decodeColdIdxReadyScopeVal(k.ScopeL4, payload[off:off+vLen])
			if err != nil {
				return 0, 0, err
			}
			off += vLen
			byEp := readyScopes[k]
			if byEp == nil {
				byEp = make(map[uint64]memReadyScopeEntry)
				readyScopes[k] = byEp
			}
			byEp[ep] = memReadyScopeEntry{scope: scope, deleted: isDel}
		}
	}
	return off, scrubSealed, nil
}

// RecordCheckpointCut records a durable cut binding and advances committedEpoch.
func (m *MemColdIndex) RecordCheckpointCut(binding ColdCheckpointCutBinding) error {
	if binding.CutEpoch == 0 || !validateColdCheckpointCutBindingCounts(&binding) {
		return fmt.Errorf("statestore/queue: invalid cold index checkpoint cut binding: %w", ErrColdIndexInvalidArg)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	if m.cutBindings == nil {
		m.cutBindings = make(map[uint64]ColdCheckpointCutBinding)
	}
	m.cutBindings[binding.CutEpoch] = binding
	if binding.CutEpoch > m.committedEpoch {
		m.committedEpoch = binding.CutEpoch
	}
	return nil
}

// GetCheckpointCut returns the durable cut binding recorded for cutEpoch.
func (m *MemColdIndex) GetCheckpointCut(cutEpoch uint64) (ColdCheckpointCutBinding, bool, error) {
	if cutEpoch == 0 {
		return ColdCheckpointCutBinding{}, false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdCheckpointCutBinding{}, false, ErrColdIndexClosed
	}
	b, ok := m.cutBindings[cutEpoch]
	return b, ok, nil
}

package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"sort"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

type memMVCCVer[V any] struct {
	epoch   uint64
	val     V
	deleted bool
}

// memOrderedMVCC maintains a strictly sorted key slice alongside per-key
// descending-epoch MVCC slices so point lookups are O(1)+O(log V) and bounded
// paginated scans and scrubs run in O(log N + MaxPhysicalKeys).
type memOrderedMVCC[K comparable, V any] struct {
	cmp  func(a, b K) int
	keys []K
	byK  map[K][]memMVCCVer[V]
}

func newMemOrderedMVCC[K comparable, V any](cmp func(a, b K) int) memOrderedMVCC[K, V] {
	return memOrderedMVCC[K, V]{
		cmp: cmp,
		byK: make(map[K][]memMVCCVer[V]),
	}
}

func (o *memOrderedMVCC[K, V]) hasEpoch(k K, ep uint64) bool {
	vers := o.byK[k]
	if len(vers) == 0 {
		return false
	}
	idx := sort.Search(len(vers), func(i int) bool { return vers[i].epoch <= ep })
	return idx < len(vers) && vers[idx].epoch == ep
}

func (o *memOrderedMVCC[K, V]) put(k K, ep uint64, val V, deleted bool) {
	vers, exists := o.byK[k]
	if !exists {
		idx := sort.Search(len(o.keys), func(i int) bool { return o.cmp(o.keys[i], k) >= 0 })
		o.keys = append(o.keys, k)
		if idx < len(o.keys)-1 {
			copy(o.keys[idx+1:], o.keys[idx:])
			o.keys[idx] = k
		}
		o.byK[k] = []memMVCCVer[V]{{epoch: ep, val: val, deleted: deleted}}
		return
	}
	idx := sort.Search(len(vers), func(i int) bool { return vers[i].epoch <= ep })
	if idx < len(vers) && vers[idx].epoch == ep {
		vers[idx] = memMVCCVer[V]{epoch: ep, val: val, deleted: deleted}
		o.byK[k] = vers
		return
	}
	vers = append(vers, memMVCCVer[V]{})
	if idx < len(vers)-1 {
		copy(vers[idx+1:], vers[idx:])
	}
	vers[idx] = memMVCCVer[V]{epoch: ep, val: val, deleted: deleted}
	o.byK[k] = vers
}

// putBulk appends without maintaining o.keys; caller must call rebuildSorted once done.
func (o *memOrderedMVCC[K, V]) putBulk(k K, ep uint64, val V, deleted bool) {
	vers := o.byK[k]
	vers = append(vers, memMVCCVer[V]{epoch: ep, val: val, deleted: deleted})
	o.byK[k] = vers
}

func (o *memOrderedMVCC[K, V]) rebuildSorted() {
	o.keys = make([]K, 0, len(o.byK))
	for k, vers := range o.byK {
		if len(vers) == 0 {
			delete(o.byK, k)
			continue
		}
		sort.Slice(vers, func(i, j int) bool { return vers[i].epoch > vers[j].epoch })
		// Deduplicate epochs if any existed in input.
		w := 1
		for r := 1; r < len(vers); r++ {
			if vers[r].epoch != vers[w-1].epoch {
				vers[w] = vers[r]
				w++
			}
		}
		o.byK[k] = vers[:w]
		o.keys = append(o.keys, k)
	}
	sort.Slice(o.keys, func(i, j int) bool { return o.cmp(o.keys[i], o.keys[j]) < 0 })
}

func (o *memOrderedMVCC[K, V]) resolve(k K, maxValidEpoch uint64, aborted []EpochRange) (V, uint64, bool) {
	var zero V
	if maxValidEpoch == 0 {
		return zero, 0, false
	}
	vers := o.byK[k]
	if len(vers) == 0 {
		return zero, 0, false
	}
	idx := sort.Search(len(vers), func(i int) bool { return vers[i].epoch <= maxValidEpoch })
	for i := idx; i < len(vers); i++ {
		ep := vers[i].epoch
		if !IsValidColdIdxEpoch(ep, maxValidEpoch, aborted) {
			continue
		}
		if vers[i].deleted {
			return zero, 0, false
		}
		return vers[i].val, ep, true
	}
	return zero, 0, false
}

func (o *memOrderedMVCC[K, V]) deleteUpTo(k K, maxEpoch uint64) {
	vers, exists := o.byK[k]
	if !exists || len(vers) == 0 {
		return
	}
	// vers is sorted descending by epoch; all indices >= idx have epoch <= maxEpoch.
	idx := sort.Search(len(vers), func(i int) bool { return vers[i].epoch <= maxEpoch })
	if idx == len(vers) {
		return
	}
	if idx == 0 {
		o.removeKey(k)
		return
	}
	var zero memMVCCVer[V]
	for i := idx; i < len(vers); i++ {
		vers[i] = zero
	}
	o.byK[k] = vers[:idx]
}

// deleteDescendingEpochs removes epochs (which must be strictly descending) from k's version list.
func (o *memOrderedMVCC[K, V]) deleteDescendingEpochs(k K, toDelete []uint64) {
	if len(toDelete) == 0 {
		return
	}
	vers := o.byK[k]
	if len(vers) == 0 {
		return
	}
	w, d := 0, 0
	for r := 0; r < len(vers); r++ {
		for d < len(toDelete) && toDelete[d] > vers[r].epoch {
			d++
		}
		if d < len(toDelete) && toDelete[d] == vers[r].epoch {
			d++
			continue
		}
		vers[w] = vers[r]
		w++
	}
	if w == 0 {
		o.removeKey(k)
		return
	}
	var zero memMVCCVer[V]
	for i := w; i < len(vers); i++ {
		vers[i] = zero
	}
	o.byK[k] = vers[:w]
}

func (o *memOrderedMVCC[K, V]) removeKey(k K) {
	delete(o.byK, k)
	idx := sort.Search(len(o.keys), func(i int) bool { return o.cmp(o.keys[i], k) >= 0 })
	if idx < len(o.keys) && o.keys[idx] == k {
		copy(o.keys[idx:], o.keys[idx+1:])
		var zero K
		o.keys[len(o.keys)-1] = zero
		o.keys = o.keys[:len(o.keys)-1]
	}
}

func (o *memOrderedMVCC[K, V]) seekGE(target K) int {
	return sort.Search(len(o.keys), func(i int) bool { return o.cmp(o.keys[i], target) >= 0 })
}

func (o *memOrderedMVCC[K, V]) seekGT(target K) int {
	return sort.Search(len(o.keys), func(i int) bool { return o.cmp(o.keys[i], target) > 0 })
}

func (o *memOrderedMVCC[K, V]) totalVersions() int {
	n := 0
	for _, k := range o.keys {
		n += len(o.byK[k])
	}
	return n
}

func compareBytes16(a, b [16]byte) int {
	return bytes.Compare(a[:], b[:])
}

func compareItemKey(a, b queue.ItemKey) int {
	return a.Compare(b)
}

func compareSingletonLockKey(a, b ColdSingletonLockKey) int {
	if c := bytes.Compare(a.ScopeL4[:], b.ScopeL4[:]); c != 0 {
		return c
	}
	return bytes.Compare(a.KeyHash[:], b.KeyHash[:])
}

func compareRunPtrKey(a, b ColdRunPtrKey) int {
	if c := a.PointerHash.Compare(b.PointerHash); c != 0 {
		return c
	}
	return bytes.Compare(a.GroupID[:], b.GroupID[:])
}

func compareRunScopeTSKey(a, b ColdRunScopeTSKey) int {
	if c := bytes.Compare(a.ScopeL4[:], b.ScopeL4[:]); c != 0 {
		return c
	}
	return compareRunScopeTSSlot(a.GroupTS, a.GroupID, b.GroupTS, b.GroupID)
}

func comparePendingFinKey(a, b ColdPendingFinalizeKey) int {
	return comparePendingFinSlot(a.EnqueueLSN, a.GroupID, b.EnqueueLSN, b.GroupID)
}

func (m *MemColdIndex) resetRunIndexesLocked() {
	m.runs = newMemOrderedMVCC[[16]byte, ColdRunMeta](compareBytes16)
	m.singletonLocks = newMemOrderedMVCC[ColdSingletonLockKey, [16]byte](compareSingletonLockKey)
	m.runItems = newMemOrderedMVCC[queue.ItemKey, [16]byte](compareItemKey)
	m.runPtrs = newMemOrderedMVCC[ColdRunPtrKey, struct{}](compareRunPtrKey)
	m.runScopeTS = newMemOrderedMVCC[ColdRunScopeTSKey, struct{}](compareRunScopeTSKey)
	m.pendingFins = newMemOrderedMVCC[ColdPendingFinalizeKey, ColdPendingFinalize](comparePendingFinKey)
	m.pendingFinItems = newMemOrderedMVCC[queue.ItemKey, ColdPendingFinalize](compareItemKey)
}

func (m *MemColdIndex) clearRunIndexesLocked() {
	m.runs = memOrderedMVCC[[16]byte, ColdRunMeta]{}
	m.singletonLocks = memOrderedMVCC[ColdSingletonLockKey, [16]byte]{}
	m.runItems = memOrderedMVCC[queue.ItemKey, [16]byte]{}
	m.runPtrs = memOrderedMVCC[ColdRunPtrKey, struct{}]{}
	m.runScopeTS = memOrderedMVCC[ColdRunScopeTSKey, struct{}]{}
	m.pendingFins = memOrderedMVCC[ColdPendingFinalizeKey, ColdPendingFinalize]{}
	m.pendingFinItems = memOrderedMVCC[queue.ItemKey, ColdPendingFinalize]{}
}

func (m *MemColdIndex) prepareRunBatchLocked(spillEpoch uint64, batch *ColdSpillBatch) (*coldRunBatchPlan, error) {
	if len(batch.Runs) == 0 && len(batch.UpdateRuns) == 0 && len(batch.RetireRuns) == 0 &&
		len(batch.PendingFinalizes) == 0 && len(batch.RetirePendingFinalizes) == 0 {
		return nil, nil
	}

	view := coldRunViewLookup{
		getRun: func(groupID [16]byte) (ColdRunMeta, bool, error) {
			r, ep, ok := m.runs.resolve(groupID, batch.RunView.MaxValidEpoch, batch.RunView.Aborted)
			if !ok {
				return ColdRunMeta{}, false, nil
			}
			r = cloneColdRunMeta(r)
			r.SpillEpoch = ep
			return r, true, nil
		},
		getLock: func(scopeL4, keyHash [16]byte) ([16]byte, bool, error) {
			gid, _, ok := m.singletonLocks.resolve(ColdSingletonLockKey{ScopeL4: scopeL4, KeyHash: keyHash}, batch.RunView.MaxValidEpoch, batch.RunView.Aborted)
			return gid, ok, nil
		},
		getRunByItem: func(itemKey queue.ItemKey) ([16]byte, bool, error) {
			gid, _, ok := m.runItems.resolve(itemKey, batch.RunView.MaxValidEpoch, batch.RunView.Aborted)
			return gid, ok, nil
		},
		getFinByItem: func(itemKey queue.ItemKey) (ColdPendingFinalize, bool, error) {
			pf, ep, ok := m.pendingFinItems.resolve(itemKey, batch.RunView.MaxValidEpoch, batch.RunView.Aborted)
			if !ok {
				return ColdPendingFinalize{}, false, nil
			}
			pf.SpillEpoch = ep
			return pf, true, nil
		},
	}

	plan, err := buildColdRunBatchPlan(spillEpoch, m.maxWrittenEpoch, batch, view)
	if err != nil || plan == nil {
		return nil, err
	}

	// Pre-validate same-epoch DB collisions across all 7 families before mutating anything.
	if spillEpoch <= m.maxWrittenEpoch {
		for i := range plan.liveRuns {
			if m.runs.hasEpoch(plan.liveRuns[i].GroupID, spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.retireRuns {
			if m.runs.hasEpoch(plan.retireRuns[i], spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.liveLocks {
			if m.singletonLocks.hasEpoch(plan.liveLocks[i].Key, spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to singleton lock key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.retireLocks {
			if m.singletonLocks.hasEpoch(plan.retireLocks[i], spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to singleton lock key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.liveItems {
			if m.runItems.hasEpoch(plan.liveItems[i].ItemIDHash, spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run item key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.retireItems {
			if m.runItems.hasEpoch(plan.retireItems[i], spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run item key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.livePtrs {
			if m.runPtrs.hasEpoch(plan.livePtrs[i], spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run pointer key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.retirePtrs {
			if m.runPtrs.hasEpoch(plan.retirePtrs[i], spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run pointer key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.liveScopeTS {
			if m.runScopeTS.hasEpoch(plan.liveScopeTS[i], spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run scope-ts key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.retireScopeTS {
			if m.runScopeTS.hasEpoch(plan.retireScopeTS[i], spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to run scope-ts key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.livePendingFin {
			pf := &plan.livePendingFin[i]
			fk := ColdPendingFinalizeKey{EnqueueLSN: pf.EnqueueLSN, GroupID: pf.GroupID}
			if m.pendingFins.hasEpoch(fk, spillEpoch) || m.pendingFinItems.hasEpoch(queue.FinalizeItemKey(pf.GroupID), spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to pending finalize key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
		for i := range plan.retirePending {
			pk := plan.retirePending[i]
			if m.pendingFins.hasEpoch(pk, spillEpoch) || m.pendingFinItems.hasEpoch(queue.FinalizeItemKey(pk.GroupID), spillEpoch) {
				return nil, fmt.Errorf("statestore/queue: duplicate write to pending finalize key at epoch %d: %w", spillEpoch, ErrColdIndexInvalidArg)
			}
		}
	}

	return plan, nil
}

func (m *MemColdIndex) applyRunBatchLocked(spillEpoch uint64, plan *coldRunBatchPlan) {
	if plan == nil {
		return
	}
	for i := range plan.liveRuns {
		r := cloneColdRunMeta(plan.liveRuns[i])
		r.SpillEpoch = spillEpoch
		m.runs.put(r.GroupID, spillEpoch, r, false)
	}
	for i := range plan.retireRuns {
		m.runs.put(plan.retireRuns[i], spillEpoch, ColdRunMeta{}, true)
	}
	for i := range plan.liveLocks {
		ll := &plan.liveLocks[i]
		m.singletonLocks.put(ll.Key, spillEpoch, ll.GroupID, false)
	}
	for i := range plan.retireLocks {
		m.singletonLocks.put(plan.retireLocks[i], spillEpoch, [16]byte{}, true)
	}
	for i := range plan.liveItems {
		li := &plan.liveItems[i]
		m.runItems.put(li.ItemIDHash, spillEpoch, li.GroupID, false)
	}
	for i := range plan.retireItems {
		m.runItems.put(plan.retireItems[i], spillEpoch, [16]byte{}, true)
	}
	for i := range plan.livePtrs {
		m.runPtrs.put(plan.livePtrs[i], spillEpoch, struct{}{}, false)
	}
	for i := range plan.retirePtrs {
		m.runPtrs.put(plan.retirePtrs[i], spillEpoch, struct{}{}, true)
	}
	for i := range plan.liveScopeTS {
		m.runScopeTS.put(plan.liveScopeTS[i], spillEpoch, struct{}{}, false)
	}
	for i := range plan.retireScopeTS {
		m.runScopeTS.put(plan.retireScopeTS[i], spillEpoch, struct{}{}, true)
	}
	for i := range plan.livePendingFin {
		pf := plan.livePendingFin[i]
		pf.SpillEpoch = spillEpoch
		fk := ColdPendingFinalizeKey{EnqueueLSN: pf.EnqueueLSN, GroupID: pf.GroupID}
		m.pendingFins.put(fk, spillEpoch, pf, false)
		m.pendingFinItems.put(queue.FinalizeItemKey(pf.GroupID), spillEpoch, pf, false)
	}
	for i := range plan.retirePending {
		pk := plan.retirePending[i]
		m.pendingFins.put(pk, spillEpoch, ColdPendingFinalize{}, true)
		m.pendingFinItems.put(queue.FinalizeItemKey(pk.GroupID), spillEpoch, ColdPendingFinalize{}, true)
	}
}

// DeleteRunKeys physically purges 't', 'l', 'u', 'v', 'w', 'f', and derived 'k'
// records with spillEpoch <= maxSpillEpoch without modifying MaxWrittenEpoch.
func (m *MemColdIndex) DeleteRunKeys(maxSpillEpoch uint64, keys ColdRunDeleteKeys) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrColdIndexClosed
	}
	if maxSpillEpoch == 0 {
		return nil
	}
	for _, gid := range keys.Runs {
		m.runs.deleteUpTo(gid, maxSpillEpoch)
	}
	for _, lk := range keys.SingletonLocks {
		m.singletonLocks.deleteUpTo(lk, maxSpillEpoch)
	}
	for _, ik := range keys.Items {
		m.runItems.deleteUpTo(ik, maxSpillEpoch)
	}
	for _, vk := range keys.Ptrs {
		m.runPtrs.deleteUpTo(vk, maxSpillEpoch)
	}
	for _, wk := range keys.ScopeTS {
		m.runScopeTS.deleteUpTo(wk, maxSpillEpoch)
	}
	for _, fk := range keys.PendingFinalizes {
		m.pendingFins.deleteUpTo(fk, maxSpillEpoch)
	}
	kTargets := groupPendingFinalizeDeleteTargets(keys.PendingFinalizes)
	for i := range kTargets {
		tgt := &kTargets[i]
		vers := m.pendingFinItems.byK[tgt.itemKey]
		if len(vers) == 0 {
			continue
		}
		start := sort.Search(len(vers), func(j int) bool { return vers[j].epoch <= maxSpillEpoch })
		if start >= len(vers) {
			continue
		}
		sub := vers[start:]
		delMask := make([]bool, len(sub))
		hasOlderUnmatchedLive := false
		for j := len(sub) - 1; j >= 0; j-- {
			if sub[j].deleted {
				if !hasOlderUnmatchedLive {
					delMask[j] = true
				}
				continue
			}
			if tgt.matches(sub[j].val.EnqueueLSN) {
				delMask[j] = true
			} else {
				hasOlderUnmatchedLive = true
			}
		}
		var toDelete []uint64
		for j, del := range delMask {
			if del {
				toDelete = append(toDelete, sub[j].epoch)
			}
		}
		m.pendingFinItems.deleteDescendingEpochs(tgt.itemKey, toDelete)
	}
	return nil
}

// GetColdRun returns the live evicted run record ('t') for groupID under
// (maxValidEpoch, aborted).
func (m *MemColdIndex) GetColdRun(groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) (ColdRunMeta, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdRunMeta{}, false, ErrColdIndexClosed
	}
	r, ep, ok := m.runs.resolve(groupID, maxValidEpoch, aborted)
	if !ok {
		return ColdRunMeta{}, false, nil
	}
	r = cloneColdRunMeta(r)
	r.SpillEpoch = ep
	return r, true, nil
}

// GetColdSingletonLock returns the owning GroupID for an evicted singleton
// lock ('l') under (maxValidEpoch, aborted).
func (m *MemColdIndex) GetColdSingletonLock(scopeL4, keyHash [16]byte, maxValidEpoch uint64, aborted []EpochRange) ([16]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return [16]byte{}, false, ErrColdIndexClosed
	}
	gid, _, ok := m.singletonLocks.resolve(ColdSingletonLockKey{ScopeL4: scopeL4, KeyHash: keyHash}, maxValidEpoch, aborted)
	return gid, ok, nil
}

// GetColdRunByItem returns the owning GroupID for an evicted run item ('u')
// under (maxValidEpoch, aborted).
func (m *MemColdIndex) GetColdRunByItem(itemIDHash queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) ([16]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return [16]byte{}, false, ErrColdIndexClosed
	}
	gid, _, ok := m.runItems.resolve(itemIDHash, maxValidEpoch, aborted)
	return gid, ok, nil
}

// GetColdPendingFinalize returns the live pending-finalize record ('f') for
// (enqueueLSN, groupID) under (maxValidEpoch, aborted).
func (m *MemColdIndex) GetColdPendingFinalize(enqueueLSN uint64, groupID [16]byte, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdPendingFinalize{}, false, ErrColdIndexClosed
	}
	pf, ep, ok := m.pendingFins.resolve(ColdPendingFinalizeKey{EnqueueLSN: enqueueLSN, GroupID: groupID}, maxValidEpoch, aborted)
	if !ok {
		return ColdPendingFinalize{}, false, nil
	}
	pf.SpillEpoch = ep
	return pf, true, nil
}

// GetColdPendingFinalizeByItemKey returns the live pending-finalize record ('k')
// for itemKey (queue.FinalizeItemKey(groupID)) under (maxValidEpoch, aborted).
func (m *MemColdIndex) GetColdPendingFinalizeByItemKey(itemKey queue.ItemKey, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalize, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdPendingFinalize{}, false, ErrColdIndexClosed
	}
	pf, ep, ok := m.pendingFinItems.resolve(itemKey, maxValidEpoch, aborted)
	if !ok {
		return ColdPendingFinalize{}, false, nil
	}
	pf.SpillEpoch = ep
	return pf, true, nil
}

// ListColdRunsByPointer scans 'v' in O(log N + MaxPhysicalKeys) using the
// sorted runPtrs key slice.
func (m *MemColdIndex) ListColdRunsByPointer(opts ColdRunByPointerListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdRunByPointerListResult, error) {
	if err := validateColdRunByPointerListOptions(&opts); err != nil {
		return ColdRunByPointerListResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdRunByPointerListResult{}, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 || len(m.runPtrs.keys) == 0 {
		return ColdRunByPointerListResult{}, nil
	}

	resumingSlotAtEpoch := opts.HasCursor && opts.HasEpochCursor && opts.BeforeEpoch > 1
	var startIdx int
	if opts.HasCursor {
		cursorKey := ColdRunPtrKey{PointerHash: opts.PointerHash, GroupID: opts.AfterGroupID}
		if resumingSlotAtEpoch {
			startIdx = m.runPtrs.seekGE(cursorKey)
		} else {
			startIdx = m.runPtrs.seekGT(cursorKey)
		}
	} else {
		startIdx = m.runPtrs.seekGE(ColdRunPtrKey{PointerHash: opts.PointerHash})
	}

	maxPhys := opts.MaxPhysicalKeys
	var (
		res               ColdRunByPointerListResult
		curGID            [16]byte
		hasCur            bool
		resolvedCur       bool
		lastExaminedEpoch uint64
		hasLastCompleted  bool
		lastCompGID       [16]byte
	)
	setNextCursor := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterGroupID = lastCompGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterGroupID = opts.AfterGroupID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		}
	}

	for idx := startIdx; idx < len(m.runPtrs.keys); idx++ {
		k := m.runPtrs.keys[idx]
		if k.PointerHash != opts.PointerHash {
			break
		}
		vers := m.runPtrs.byK[k]
		if len(vers) == 0 {
			continue
		}
		vStart := 0
		if resumingSlotAtEpoch && k.GroupID == opts.AfterGroupID {
			vStart = sort.Search(len(vers), func(i int) bool { return vers[i].epoch < opts.BeforeEpoch })
			if vStart >= len(vers) {
				continue
			}
		}

		if hasCur && k.GroupID != curGID {
			hasLastCompleted = true
			lastCompGID = curGID
			hasCur = false
			resolvedCur = false
			lastExaminedEpoch = 0
		}

		for vIdx := vStart; vIdx < len(vers); vIdx++ {
			if maxPhys > 0 && res.PhysicalKeysExamined >= maxPhys {
				res.HitPhysicalBudget = true
				res.HasMore = true
				if hasCur && !resolvedCur {
					if lastExaminedEpoch > 1 {
						res.HasNextCursor = true
						res.NextAfterGroupID = curGID
						res.HasNextEpochCursor = true
						res.NextBeforeEpoch = lastExaminedEpoch
					} else {
						hasLastCompleted = true
						lastCompGID = curGID
						setNextCursor()
					}
				} else {
					setNextCursor()
				}
				return res, nil
			}
			res.PhysicalKeysExamined++
			if !hasCur || k.GroupID != curGID {
				curGID = k.GroupID
				hasCur = true
				resolvedCur = false
				lastExaminedEpoch = 0
			}
			if resolvedCur {
				continue
			}
			v := vers[vIdx]
			lastExaminedEpoch = v.epoch
			if !IsValidColdIdxEpoch(v.epoch, maxValidEpoch, aborted) {
				continue
			}
			resolvedCur = true
			if v.deleted {
				hasLastCompleted = true
				lastCompGID = k.GroupID
				continue
			}
			if len(res.Entries) == opts.Limit {
				res.HasMore = true
				setNextCursor()
				return res, nil
			}
			res.Entries = append(res.Entries, ColdRunByPointerEntry{
				PointerHash: k.PointerHash,
				GroupID:     k.GroupID,
				SpillEpoch:  v.epoch,
			})
			hasLastCompleted = true
			lastCompGID = k.GroupID
		}
	}
	return res, nil
}

// ListColdRunsByScopeTS scans 'w' in O(log N + MaxPhysicalKeys) using the
// sorted runScopeTS key slice.
func (m *MemColdIndex) ListColdRunsByScopeTS(opts ColdRunByScopeTSListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdRunByScopeTSListResult, error) {
	if err := validateColdRunByScopeTSListOptions(&opts); err != nil {
		return ColdRunByScopeTSListResult{}, err
	}
	if opts.HasStartMS && opts.HasEndMS && opts.StartMS > opts.EndMS {
		return ColdRunByScopeTSListResult{}, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdRunByScopeTSListResult{}, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 || len(m.runScopeTS.keys) == 0 {
		return ColdRunByScopeTSListResult{}, nil
	}

	resumingSlotAtEpoch := opts.HasCursor && opts.HasEpochCursor && opts.BeforeEpoch > 1
	var startIdx int
	if opts.HasCursor {
		if opts.HasStartMS && opts.AfterGroupTS < opts.StartMS {
			startIdx = m.runScopeTS.seekGE(ColdRunScopeTSKey{ScopeL4: opts.ScopeL4, GroupTS: opts.StartMS})
		} else {
			cursorKey := ColdRunScopeTSKey{ScopeL4: opts.ScopeL4, GroupTS: opts.AfterGroupTS, GroupID: opts.AfterGroupID}
			if resumingSlotAtEpoch {
				startIdx = m.runScopeTS.seekGE(cursorKey)
			} else {
				startIdx = m.runScopeTS.seekGT(cursorKey)
			}
		}
	} else if opts.HasStartMS {
		startIdx = m.runScopeTS.seekGE(ColdRunScopeTSKey{ScopeL4: opts.ScopeL4, GroupTS: opts.StartMS})
	} else {
		// Lowest possible GroupTS is math.MinInt64.
		startIdx = m.runScopeTS.seekGE(ColdRunScopeTSKey{ScopeL4: opts.ScopeL4, GroupTS: -1 << 63})
	}

	maxPhys := opts.MaxPhysicalKeys
	var (
		res               ColdRunByScopeTSListResult
		curTS             int64
		curGID            [16]byte
		hasCur            bool
		resolvedCur       bool
		lastExaminedEpoch uint64
		hasLastCompleted  bool
		lastCompTS        int64
		lastCompGID       [16]byte
	)
	setNextCursor := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterGroupTS = lastCompTS
			res.NextAfterGroupID = lastCompGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterGroupTS = opts.AfterGroupTS
			res.NextAfterGroupID = opts.AfterGroupID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		}
	}

	for idx := startIdx; idx < len(m.runScopeTS.keys); idx++ {
		k := m.runScopeTS.keys[idx]
		if k.ScopeL4 != opts.ScopeL4 {
			break
		}
		if opts.HasEndMS && k.GroupTS > opts.EndMS {
			break
		}
		if opts.HasStartMS && k.GroupTS < opts.StartMS {
			continue
		}
		vers := m.runScopeTS.byK[k]
		if len(vers) == 0 {
			continue
		}
		vStart := 0
		if resumingSlotAtEpoch && k.GroupTS == opts.AfterGroupTS && k.GroupID == opts.AfterGroupID {
			vStart = sort.Search(len(vers), func(i int) bool { return vers[i].epoch < opts.BeforeEpoch })
			if vStart >= len(vers) {
				continue
			}
		}

		if hasCur && (k.GroupTS != curTS || k.GroupID != curGID) {
			hasLastCompleted = true
			lastCompTS = curTS
			lastCompGID = curGID
			hasCur = false
			resolvedCur = false
			lastExaminedEpoch = 0
		}

		for vIdx := vStart; vIdx < len(vers); vIdx++ {
			if maxPhys > 0 && res.PhysicalKeysExamined >= maxPhys {
				res.HitPhysicalBudget = true
				res.HasMore = true
				if hasCur && !resolvedCur {
					if lastExaminedEpoch > 1 {
						res.HasNextCursor = true
						res.NextAfterGroupTS = curTS
						res.NextAfterGroupID = curGID
						res.HasNextEpochCursor = true
						res.NextBeforeEpoch = lastExaminedEpoch
					} else {
						hasLastCompleted = true
						lastCompTS = curTS
						lastCompGID = curGID
						setNextCursor()
					}
				} else {
					setNextCursor()
				}
				return res, nil
			}
			res.PhysicalKeysExamined++
			if !hasCur || k.GroupTS != curTS || k.GroupID != curGID {
				curTS = k.GroupTS
				curGID = k.GroupID
				hasCur = true
				resolvedCur = false
				lastExaminedEpoch = 0
			}
			if resolvedCur {
				continue
			}
			v := vers[vIdx]
			lastExaminedEpoch = v.epoch
			if !IsValidColdIdxEpoch(v.epoch, maxValidEpoch, aborted) {
				continue
			}
			resolvedCur = true
			if v.deleted {
				hasLastCompleted = true
				lastCompTS = k.GroupTS
				lastCompGID = k.GroupID
				continue
			}
			if len(res.Entries) == opts.Limit {
				res.HasMore = true
				setNextCursor()
				return res, nil
			}
			res.Entries = append(res.Entries, ColdRunByScopeTSEntry{
				ScopeL4:    k.ScopeL4,
				GroupTS:    k.GroupTS,
				GroupID:    k.GroupID,
				SpillEpoch: v.epoch,
			})
			hasLastCompleted = true
			lastCompTS = k.GroupTS
			lastCompGID = k.GroupID
		}
	}
	return res, nil
}

// ListColdRunsAll scans 't' in O(log N + MaxPhysicalKeys) using the sorted runs
// key slice.
func (m *MemColdIndex) ListColdRunsAll(opts ColdRunListAllOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdRunListAllResult, error) {
	if err := validateColdRunListAllOptions(&opts); err != nil {
		return ColdRunListAllResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdRunListAllResult{}, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 || len(m.runs.keys) == 0 {
		return ColdRunListAllResult{}, nil
	}

	resumingSlotAtEpoch := opts.HasCursor && opts.HasEpochCursor && opts.BeforeEpoch > 1
	var startIdx int
	if opts.HasCursor {
		if resumingSlotAtEpoch {
			startIdx = m.runs.seekGE(opts.AfterGroupID)
		} else {
			startIdx = m.runs.seekGT(opts.AfterGroupID)
		}
	}

	maxPhys := opts.MaxPhysicalKeys
	var (
		res               ColdRunListAllResult
		curGID            [16]byte
		hasCur            bool
		resolvedCur       bool
		lastExaminedEpoch uint64
		hasLastCompleted  bool
		lastCompGID       [16]byte
	)
	setNextCursor := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterGroupID = lastCompGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterGroupID = opts.AfterGroupID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		}
	}

	for idx := startIdx; idx < len(m.runs.keys); idx++ {
		gid := m.runs.keys[idx]
		vers := m.runs.byK[gid]
		if len(vers) == 0 {
			continue
		}
		vStart := 0
		if resumingSlotAtEpoch && gid == opts.AfterGroupID {
			vStart = sort.Search(len(vers), func(i int) bool { return vers[i].epoch < opts.BeforeEpoch })
			if vStart >= len(vers) {
				continue
			}
		}

		if hasCur && gid != curGID {
			hasLastCompleted = true
			lastCompGID = curGID
			hasCur = false
			resolvedCur = false
			lastExaminedEpoch = 0
		}

		for vIdx := vStart; vIdx < len(vers); vIdx++ {
			if maxPhys > 0 && res.PhysicalKeysExamined >= maxPhys {
				res.HitPhysicalBudget = true
				res.HasMore = true
				if hasCur && !resolvedCur {
					if lastExaminedEpoch > 1 {
						res.HasNextCursor = true
						res.NextAfterGroupID = curGID
						res.HasNextEpochCursor = true
						res.NextBeforeEpoch = lastExaminedEpoch
					} else {
						hasLastCompleted = true
						lastCompGID = curGID
						setNextCursor()
					}
				} else {
					setNextCursor()
				}
				return res, nil
			}
			res.PhysicalKeysExamined++
			if !hasCur || gid != curGID {
				curGID = gid
				hasCur = true
				resolvedCur = false
				lastExaminedEpoch = 0
			}
			if resolvedCur {
				continue
			}
			v := vers[vIdx]
			lastExaminedEpoch = v.epoch
			if !IsValidColdIdxEpoch(v.epoch, maxValidEpoch, aborted) {
				continue
			}
			resolvedCur = true
			if v.deleted {
				hasLastCompleted = true
				lastCompGID = gid
				continue
			}
			if len(res.Runs) == opts.Limit {
				res.HasMore = true
				setNextCursor()
				return res, nil
			}
			meta := cloneColdRunMeta(v.val)
			meta.SpillEpoch = v.epoch
			res.Runs = append(res.Runs, meta)
			hasLastCompleted = true
			lastCompGID = gid
		}
	}
	return res, nil
}

// ListColdPendingFinalizes scans 'f' in O(log N + MaxPhysicalKeys) using the
// sorted pendingFins key slice.
func (m *MemColdIndex) ListColdPendingFinalizes(opts ColdPendingFinalizeListOptions, maxValidEpoch uint64, aborted []EpochRange) (ColdPendingFinalizeListResult, error) {
	if err := validateColdPendingFinalizeListOptions(&opts); err != nil {
		return ColdPendingFinalizeListResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ColdPendingFinalizeListResult{}, ErrColdIndexClosed
	}
	if maxValidEpoch == 0 || len(m.pendingFins.keys) == 0 {
		return ColdPendingFinalizeListResult{}, nil
	}

	resumingSlotAtEpoch := opts.HasCursor && opts.HasEpochCursor && opts.BeforeEpoch > 1
	var startIdx int
	if opts.HasCursor {
		cursorKey := ColdPendingFinalizeKey{EnqueueLSN: opts.AfterEnqueueLSN, GroupID: opts.AfterGroupID}
		if resumingSlotAtEpoch {
			startIdx = m.pendingFins.seekGE(cursorKey)
		} else {
			startIdx = m.pendingFins.seekGT(cursorKey)
		}
	}

	maxPhys := opts.MaxPhysicalKeys
	var (
		res               ColdPendingFinalizeListResult
		curLSN            uint64
		curGID            [16]byte
		hasCur            bool
		resolvedCur       bool
		lastExaminedEpoch uint64
		hasLastCompleted  bool
		lastCompLSN       uint64
		lastCompGID       [16]byte
	)
	setNextCursor := func() {
		if hasLastCompleted {
			res.HasNextCursor = true
			res.NextAfterEnqueueLSN = lastCompLSN
			res.NextAfterGroupID = lastCompGID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		} else if opts.HasCursor {
			res.HasNextCursor = true
			res.NextAfterEnqueueLSN = opts.AfterEnqueueLSN
			res.NextAfterGroupID = opts.AfterGroupID
			res.HasNextEpochCursor = false
			res.NextBeforeEpoch = 0
		}
	}

	for idx := startIdx; idx < len(m.pendingFins.keys); idx++ {
		k := m.pendingFins.keys[idx]
		vers := m.pendingFins.byK[k]
		if len(vers) == 0 {
			continue
		}
		vStart := 0
		if resumingSlotAtEpoch && k.EnqueueLSN == opts.AfterEnqueueLSN && k.GroupID == opts.AfterGroupID {
			vStart = sort.Search(len(vers), func(i int) bool { return vers[i].epoch < opts.BeforeEpoch })
			if vStart >= len(vers) {
				continue
			}
		}

		if hasCur && (k.EnqueueLSN != curLSN || k.GroupID != curGID) {
			hasLastCompleted = true
			lastCompLSN = curLSN
			lastCompGID = curGID
			hasCur = false
			resolvedCur = false
			lastExaminedEpoch = 0
		}

		for vIdx := vStart; vIdx < len(vers); vIdx++ {
			if maxPhys > 0 && res.PhysicalKeysExamined >= maxPhys {
				res.HitPhysicalBudget = true
				res.HasMore = true
				if hasCur && !resolvedCur {
					if lastExaminedEpoch > 1 {
						res.HasNextCursor = true
						res.NextAfterEnqueueLSN = curLSN
						res.NextAfterGroupID = curGID
						res.HasNextEpochCursor = true
						res.NextBeforeEpoch = lastExaminedEpoch
					} else {
						hasLastCompleted = true
						lastCompLSN = curLSN
						lastCompGID = curGID
						setNextCursor()
					}
				} else {
					setNextCursor()
				}
				return res, nil
			}
			res.PhysicalKeysExamined++
			if !hasCur || k.EnqueueLSN != curLSN || k.GroupID != curGID {
				curLSN = k.EnqueueLSN
				curGID = k.GroupID
				hasCur = true
				resolvedCur = false
				lastExaminedEpoch = 0
			}
			if resolvedCur {
				continue
			}
			v := vers[vIdx]
			lastExaminedEpoch = v.epoch
			if !IsValidColdIdxEpoch(v.epoch, maxValidEpoch, aborted) {
				continue
			}
			resolvedCur = true
			if v.deleted {
				hasLastCompleted = true
				lastCompLSN = k.EnqueueLSN
				lastCompGID = k.GroupID
				continue
			}
			if len(res.Entries) == opts.Limit {
				res.HasMore = true
				setNextCursor()
				return res, nil
			}
			pf := v.val
			pf.SpillEpoch = v.epoch
			res.Entries = append(res.Entries, pf)
			hasLastCompleted = true
			lastCompLSN = k.EnqueueLSN
			lastCompGID = k.GroupID
		}
	}
	return res, nil
}

// scrubMemOrderedMVCCPhase runs crash-safe bounded scrub on one memOrderedMVCC
// index in O(log N + maxKeys), matching scrubPebbleRunPhase's marker-retention
// semantics.
func scrubMemOrderedMVCCPhase[K comparable, V any](
	ctx context.Context,
	o *memOrderedMVCC[K, V],
	nextKey []byte,
	encodePrefix func(k K) []byte,
	encodeWithEpoch func(k K, ep uint64) []byte,
	decodeCursor func(nextKey []byte) (K, uint64, bool, error),
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	stats *ColdIndexScrubStats,
) (hitBudget bool, outNextKey []byte, err error) {
	if len(o.keys) == 0 {
		return false, nil, nil
	}

	startIdx := 0
	var cursorKey K
	var cursorMaxEp uint64
	hasCursorEp := false
	if len(nextKey) > 0 {
		var dErr error
		cursorKey, cursorMaxEp, hasCursorEp, dErr = decodeCursor(nextKey)
		if dErr != nil {
			return false, nil, dErr
		}
		startIdx = o.seekGE(cursorKey)
	}

	idx := startIdx
	for idx < len(o.keys) {
		if err := ctx.Err(); err != nil {
			return false, nil, err
		}
		k := o.keys[idx]
		vers := o.byK[k]
		if len(vers) == 0 {
			o.removeKey(k)
			continue
		}

		vStart := 0
		if hasCursorEp && k == cursorKey {
			vStart = sort.Search(len(vers), func(i int) bool { return vers[i].epoch <= cursorMaxEp })
		}
		hasCursorEp = false

		sawValidInRange := false
		hasHoldingDel := false
		var holdingDelEp uint64
		var olderDeletes []uint64
		stoppedMidGroup := false

		for vIdx := vStart; vIdx < len(vers); vIdx++ {
			stats.Scanned++
			v := vers[vIdx]
			if v.epoch > maxEpoch {
				if stats.Scanned >= maxKeys {
					return true, encodeWithEpoch(k, maxEpoch), nil
				}
				continue
			}

			if IsEpochAborted(v.epoch, aborted) {
				olderDeletes = append(olderDeletes, v.epoch)
			} else if sawValidInRange {
				olderDeletes = append(olderDeletes, v.epoch)
			} else {
				sawValidInRange = true
				if v.deleted {
					hasHoldingDel = true
					holdingDelEp = v.epoch
				}
			}

			// Mid-group bounded stop: retain holdingDelEp if older versions remain.
			if stats.Scanned >= maxKeys && len(olderDeletes) > 0 {
				if vIdx+1 < len(vers) {
					o.deleteDescendingEpochs(k, olderDeletes)
					stats.Deleted += len(olderDeletes)
					return true, encodeWithEpoch(k, maxEpoch), nil
				}
				stoppedMidGroup = true
				break
			}
		}

		// Group complete: delete olderDeletes AND holdingDelEp together.
		if hasHoldingDel {
			// Insert holdingDelEp into olderDeletes preserving descending order.
			pos := sort.Search(len(olderDeletes), func(i int) bool { return olderDeletes[i] <= holdingDelEp })
			olderDeletes = append(olderDeletes, 0)
			if pos < len(olderDeletes)-1 {
				copy(olderDeletes[pos+1:], olderDeletes[pos:])
			}
			olderDeletes[pos] = holdingDelEp
		}
		removedEntireKey := false
		if len(olderDeletes) > 0 {
			beforeLen := len(o.keys)
			o.deleteDescendingEpochs(k, olderDeletes)
			stats.Deleted += len(olderDeletes)
			removedEntireKey = len(o.keys) < beforeLen
		}
		if !removedEntireKey {
			idx++
		}
		if stats.Scanned >= maxKeys || stoppedMidGroup {
			if idx < len(o.keys) {
				return true, encodePrefix(o.keys[idx]), nil
			}
			return false, nil, nil
		}
	}
	return false, nil, nil
}

func (m *MemColdIndex) scrubRunPhasesLocked(
	ctx context.Context,
	nextPhase uint8,
	nextKey []byte,
	maxKeys int,
	maxEpoch uint64,
	aborted []EpochRange,
	stats *ColdIndexScrubStats,
) (uint8, []byte, error) {
	if nextPhase == coldIdxScrubPhaseRun && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hit, nk, err := scrubMemOrderedMVCCPhase(
			ctx, &m.runs, nextKey,
			func(gid [16]byte) []byte {
				b := make([]byte, 1+16)
				b[0] = coldIdxPrefixRun
				copy(b[1:17], gid[:])
				return b
			},
			func(gid [16]byte, ep uint64) []byte {
				var b [coldIdxRunKeyLen]byte
				encodeColdIdxRunKey(&b, gid, ep)
				return b[:]
			},
			func(nk []byte) ([16]byte, uint64, bool, error) {
				if (len(nk) != 1+16 && len(nk) != coldIdxRunKeyLen) || nk[0] != coldIdxPrefixRun {
					return [16]byte{}, 0, false, fmt.Errorf("%w: invalid run scrub cursor", ErrColdIndexCorrupt)
				}
				var gid [16]byte
				copy(gid[:], nk[1:17])
				if len(nk) == coldIdxRunKeyLen {
					return gid, ^binary.BigEndian.Uint64(nk[17:25]), true, nil
				}
				return gid, 0, false, nil
			},
			maxKeys, maxEpoch, aborted, stats,
		)
		if err != nil {
			return nextPhase, nextKey, err
		}
		if hit {
			return nextPhase, nk, nil
		}
		nextPhase = coldIdxScrubPhaseSingletonLock
		nextKey = nil
	}

	if nextPhase == coldIdxScrubPhaseSingletonLock && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hit, nk, err := scrubMemOrderedMVCCPhase(
			ctx, &m.singletonLocks, nextKey,
			func(lk ColdSingletonLockKey) []byte {
				b := make([]byte, 1+16+16)
				b[0] = coldIdxPrefixSingletonLock
				copy(b[1:17], lk.ScopeL4[:])
				copy(b[17:33], lk.KeyHash[:])
				return b
			},
			func(lk ColdSingletonLockKey, ep uint64) []byte {
				var b [coldIdxSingletonLockKeyLen]byte
				encodeColdIdxSingletonLockKey(&b, lk.ScopeL4, lk.KeyHash, ep)
				return b[:]
			},
			func(nk []byte) (ColdSingletonLockKey, uint64, bool, error) {
				if (len(nk) != 1+16+16 && len(nk) != coldIdxSingletonLockKeyLen) || nk[0] != coldIdxPrefixSingletonLock {
					return ColdSingletonLockKey{}, 0, false, fmt.Errorf("%w: invalid singleton lock scrub cursor", ErrColdIndexCorrupt)
				}
				var lk ColdSingletonLockKey
				copy(lk.ScopeL4[:], nk[1:17])
				copy(lk.KeyHash[:], nk[17:33])
				if len(nk) == coldIdxSingletonLockKeyLen {
					return lk, ^binary.BigEndian.Uint64(nk[33:41]), true, nil
				}
				return lk, 0, false, nil
			},
			maxKeys, maxEpoch, aborted, stats,
		)
		if err != nil {
			return nextPhase, nextKey, err
		}
		if hit {
			return nextPhase, nk, nil
		}
		nextPhase = coldIdxScrubPhaseRunItem
		nextKey = nil
	}

	if nextPhase == coldIdxScrubPhaseRunItem && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hit, nk, err := scrubMemOrderedMVCCPhase(
			ctx, &m.runItems, nextKey,
			func(ik queue.ItemKey) []byte {
				b := make([]byte, 1+16)
				b[0] = coldIdxPrefixRunItem
				copy(b[1:17], ik[:])
				return b
			},
			func(ik queue.ItemKey, ep uint64) []byte {
				var b [coldIdxRunItemKeyLen]byte
				encodeColdIdxRunItemKey(&b, ik, ep)
				return b[:]
			},
			func(nk []byte) (queue.ItemKey, uint64, bool, error) {
				if (len(nk) != 1+16 && len(nk) != coldIdxRunItemKeyLen) || nk[0] != coldIdxPrefixRunItem {
					return queue.ItemKey{}, 0, false, fmt.Errorf("%w: invalid run item scrub cursor", ErrColdIndexCorrupt)
				}
				var ik queue.ItemKey
				copy(ik[:], nk[1:17])
				if len(nk) == coldIdxRunItemKeyLen {
					return ik, ^binary.BigEndian.Uint64(nk[17:25]), true, nil
				}
				return ik, 0, false, nil
			},
			maxKeys, maxEpoch, aborted, stats,
		)
		if err != nil {
			return nextPhase, nextKey, err
		}
		if hit {
			return nextPhase, nk, nil
		}
		nextPhase = coldIdxScrubPhaseRunPtr
		nextKey = nil
	}

	if nextPhase == coldIdxScrubPhaseRunPtr && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hit, nk, err := scrubMemOrderedMVCCPhase(
			ctx, &m.runPtrs, nextKey,
			func(vk ColdRunPtrKey) []byte {
				b := make([]byte, 1+16+16)
				b[0] = coldIdxPrefixRunPtr
				copy(b[1:17], vk.PointerHash[:])
				copy(b[17:33], vk.GroupID[:])
				return b
			},
			func(vk ColdRunPtrKey, ep uint64) []byte {
				var b [coldIdxRunPtrKeyLen]byte
				encodeColdIdxRunPtrKey(&b, vk.PointerHash, vk.GroupID, ep)
				return b[:]
			},
			func(nk []byte) (ColdRunPtrKey, uint64, bool, error) {
				if (len(nk) != 1+16+16 && len(nk) != coldIdxRunPtrKeyLen) || nk[0] != coldIdxPrefixRunPtr {
					return ColdRunPtrKey{}, 0, false, fmt.Errorf("%w: invalid run pointer scrub cursor", ErrColdIndexCorrupt)
				}
				var vk ColdRunPtrKey
				copy(vk.PointerHash[:], nk[1:17])
				copy(vk.GroupID[:], nk[17:33])
				if len(nk) == coldIdxRunPtrKeyLen {
					return vk, ^binary.BigEndian.Uint64(nk[33:41]), true, nil
				}
				return vk, 0, false, nil
			},
			maxKeys, maxEpoch, aborted, stats,
		)
		if err != nil {
			return nextPhase, nextKey, err
		}
		if hit {
			return nextPhase, nk, nil
		}
		nextPhase = coldIdxScrubPhaseRunScopeTS
		nextKey = nil
	}

	if nextPhase == coldIdxScrubPhaseRunScopeTS && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hit, nk, err := scrubMemOrderedMVCCPhase(
			ctx, &m.runScopeTS, nextKey,
			func(wk ColdRunScopeTSKey) []byte {
				b := make([]byte, 1+16+8+16)
				b[0] = coldIdxPrefixRunScopeTS
				copy(b[1:17], wk.ScopeL4[:])
				encodeOrderInt64(b[17:25], wk.GroupTS)
				copy(b[25:41], wk.GroupID[:])
				return b
			},
			func(wk ColdRunScopeTSKey, ep uint64) []byte {
				var b [coldIdxRunScopeTSKeyLen]byte
				encodeColdIdxRunScopeTSKey(&b, wk.ScopeL4, wk.GroupTS, wk.GroupID, ep)
				return b[:]
			},
			func(nk []byte) (ColdRunScopeTSKey, uint64, bool, error) {
				if (len(nk) != 1+16+8+16 && len(nk) != coldIdxRunScopeTSKeyLen) || nk[0] != coldIdxPrefixRunScopeTS {
					return ColdRunScopeTSKey{}, 0, false, fmt.Errorf("%w: invalid run scope-ts scrub cursor", ErrColdIndexCorrupt)
				}
				var wk ColdRunScopeTSKey
				copy(wk.ScopeL4[:], nk[1:17])
				wk.GroupTS = decodeOrderInt64(nk[17:25])
				copy(wk.GroupID[:], nk[25:41])
				if len(nk) == coldIdxRunScopeTSKeyLen {
					return wk, ^binary.BigEndian.Uint64(nk[41:49]), true, nil
				}
				return wk, 0, false, nil
			},
			maxKeys, maxEpoch, aborted, stats,
		)
		if err != nil {
			return nextPhase, nextKey, err
		}
		if hit {
			return nextPhase, nk, nil
		}
		nextPhase = coldIdxScrubPhasePendingFin
		nextKey = nil
	}

	if nextPhase == coldIdxScrubPhasePendingFin && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hit, nk, err := scrubMemOrderedMVCCPhase(
			ctx, &m.pendingFins, nextKey,
			func(fk ColdPendingFinalizeKey) []byte {
				b := make([]byte, 1+8+16)
				b[0] = coldIdxPrefixPendingFin
				binary.BigEndian.PutUint64(b[1:9], fk.EnqueueLSN)
				copy(b[9:25], fk.GroupID[:])
				return b
			},
			func(fk ColdPendingFinalizeKey, ep uint64) []byte {
				var b [coldIdxPendingFinKeyLen]byte
				encodeColdIdxPendingFinKey(&b, fk.EnqueueLSN, fk.GroupID, ep)
				return b[:]
			},
			func(nk []byte) (ColdPendingFinalizeKey, uint64, bool, error) {
				if (len(nk) != 1+8+16 && len(nk) != coldIdxPendingFinKeyLen) || nk[0] != coldIdxPrefixPendingFin {
					return ColdPendingFinalizeKey{}, 0, false, fmt.Errorf("%w: invalid pending finalize scrub cursor", ErrColdIndexCorrupt)
				}
				var fk ColdPendingFinalizeKey
				fk.EnqueueLSN = binary.BigEndian.Uint64(nk[1:9])
				copy(fk.GroupID[:], nk[9:25])
				if len(nk) == coldIdxPendingFinKeyLen {
					return fk, ^binary.BigEndian.Uint64(nk[25:33]), true, nil
				}
				return fk, 0, false, nil
			},
			maxKeys, maxEpoch, aborted, stats,
		)
		if err != nil {
			return nextPhase, nextKey, err
		}
		if hit {
			return nextPhase, nk, nil
		}
		nextPhase = coldIdxScrubPhasePendingFinItem
		nextKey = nil
	}

	if nextPhase == coldIdxScrubPhasePendingFinItem && (stats.Scanned < maxKeys || stats.Scanned == 0) {
		hit, nk, err := scrubMemOrderedMVCCPhase(
			ctx, &m.pendingFinItems, nextKey,
			func(ik queue.ItemKey) []byte {
				b := make([]byte, 1+16)
				b[0] = coldIdxPrefixPendingFinItem
				copy(b[1:17], ik[:])
				return b
			},
			func(ik queue.ItemKey, ep uint64) []byte {
				var b [coldIdxPendingFinItemKeyLen]byte
				encodeColdIdxPendingFinItemKey(&b, ik, ep)
				return b[:]
			},
			func(nk []byte) (queue.ItemKey, uint64, bool, error) {
				if (len(nk) != 1+16 && len(nk) != coldIdxPendingFinItemKeyLen) || nk[0] != coldIdxPrefixPendingFinItem {
					return queue.ItemKey{}, 0, false, fmt.Errorf("%w: invalid pending finalize item scrub cursor", ErrColdIndexCorrupt)
				}
				var ik queue.ItemKey
				copy(ik[:], nk[1:17])
				if len(nk) == coldIdxPendingFinItemKeyLen {
					return ik, ^binary.BigEndian.Uint64(nk[17:25]), true, nil
				}
				return ik, 0, false, nil
			},
			maxKeys, maxEpoch, aborted, stats,
		)
		if err != nil {
			return nextPhase, nextKey, err
		}
		if hit {
			return nextPhase, nk, nil
		}
		nextPhase = coldIdxScrubPhaseCutBinding
		nextKey = nil
	}

	return nextPhase, nextKey, nil
}

func (m *MemColdIndex) appendRunSnapshotSectionsLocked(buf []byte) []byte {
	// 't' runs
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.runs.totalVersions()))
	var runValScratch []byte
	for _, gid := range m.runs.keys {
		for _, v := range m.runs.byK[gid] {
			buf = append(buf, gid[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, v.epoch)
			runValScratch = encodeColdIdxRunVal(runValScratch, &v.val, v.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(runValScratch)))
			buf = append(buf, runValScratch...)
		}
	}

	// 'l' singleton locks
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.singletonLocks.totalVersions()))
	var ownerVal [coldIdxSingletonLockLiveValLen]byte
	for _, lk := range m.singletonLocks.keys {
		for _, v := range m.singletonLocks.byK[lk] {
			buf = append(buf, lk.ScopeL4[:]...)
			buf = append(buf, lk.KeyHash[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, v.epoch)
			enc := encodeColdIdxOwnerVal(&ownerVal, v.val, v.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(enc)))
			buf = append(buf, enc...)
		}
	}

	// 'u' run items
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.runItems.totalVersions()))
	for _, ik := range m.runItems.keys {
		for _, v := range m.runItems.byK[ik] {
			buf = append(buf, ik[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, v.epoch)
			enc := encodeColdIdxOwnerVal(&ownerVal, v.val, v.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(enc)))
			buf = append(buf, enc...)
		}
	}

	// 'v' pointer-to-run
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.runPtrs.totalVersions()))
	var presVal [1]byte
	for _, vk := range m.runPtrs.keys {
		for _, v := range m.runPtrs.byK[vk] {
			buf = append(buf, vk.PointerHash[:]...)
			buf = append(buf, vk.GroupID[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, v.epoch)
			enc := encodeColdIdxPresenceVal(&presVal, v.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(enc)))
			buf = append(buf, enc...)
		}
	}

	// 'w' scope-ts-to-run
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.runScopeTS.totalVersions()))
	for _, wk := range m.runScopeTS.keys {
		for _, v := range m.runScopeTS.byK[wk] {
			buf = append(buf, wk.ScopeL4[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, uint64(wk.GroupTS))
			buf = append(buf, wk.GroupID[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, v.epoch)
			enc := encodeColdIdxPresenceVal(&presVal, v.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(enc)))
			buf = append(buf, enc...)
		}
	}

	// 'f' pending finalizes
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.pendingFins.totalVersions()))
	var finVal [coldIdxPendingFinLiveValLen]byte
	for _, fk := range m.pendingFins.keys {
		for _, v := range m.pendingFins.byK[fk] {
			buf = binary.LittleEndian.AppendUint64(buf, fk.EnqueueLSN)
			buf = append(buf, fk.GroupID[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, v.epoch)
			enc := encodeColdIdxPendingFinVal(&finVal, &v.val, v.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(enc)))
			buf = append(buf, enc...)
		}
	}

	// 'k' pending finalize reverse index
	buf = binary.LittleEndian.AppendUint32(buf, uint32(m.pendingFinItems.totalVersions()))
	var finKVal [coldIdxPendingFinItemLiveValLen]byte
	for _, ik := range m.pendingFinItems.keys {
		for _, v := range m.pendingFinItems.byK[ik] {
			buf = append(buf, ik[:]...)
			buf = binary.LittleEndian.AppendUint64(buf, v.epoch)
			enc := encodeColdIdxPendingFinItemVal(&finKVal, &v.val, v.deleted)
			buf = binary.LittleEndian.AppendUint32(buf, uint32(len(enc)))
			buf = append(buf, enc...)
		}
	}

	return buf
}

func decodeMemRunSnapshotSections(payload []byte, off int, out *decodedMemColdIndexSnapshot) (int, error) {
	// 't' runs
	if len(payload)-off < 4 {
		return 0, fmt.Errorf("%w: truncated run count", ErrColdIndexCorrupt)
	}
	tCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range tCount {
		if len(payload)-off < 16+8+4 {
			return 0, fmt.Errorf("%w: truncated run record header", ErrColdIndexCorrupt)
		}
		var gid [16]byte
		copy(gid[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, fmt.Errorf("%w: truncated run record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		meta, isDel, err := decodeColdIdxRunVal(gid, ep, payload[off:off+vLen])
		if err != nil {
			return 0, err
		}
		off += vLen
		out.runs.putBulk(gid, ep, meta, isDel)
	}
	out.runs.rebuildSorted()

	// 'l' singleton locks
	if len(payload)-off < 4 {
		return 0, fmt.Errorf("%w: truncated singleton lock count", ErrColdIndexCorrupt)
	}
	lCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range lCount {
		if len(payload)-off < 16+16+8+4 {
			return 0, fmt.Errorf("%w: truncated singleton lock record header", ErrColdIndexCorrupt)
		}
		var lk ColdSingletonLockKey
		copy(lk.ScopeL4[:], payload[off:off+16])
		off += 16
		copy(lk.KeyHash[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, fmt.Errorf("%w: truncated singleton lock record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		gid, isDel, err := decodeColdIdxOwnerVal(payload[off : off+vLen])
		if err != nil {
			return 0, err
		}
		off += vLen
		out.singletonLocks.putBulk(lk, ep, gid, isDel)
	}
	out.singletonLocks.rebuildSorted()

	// 'u' run items
	if len(payload)-off < 4 {
		return 0, fmt.Errorf("%w: truncated run item count", ErrColdIndexCorrupt)
	}
	uCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range uCount {
		if len(payload)-off < 16+8+4 {
			return 0, fmt.Errorf("%w: truncated run item record header", ErrColdIndexCorrupt)
		}
		var ik queue.ItemKey
		copy(ik[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, fmt.Errorf("%w: truncated run item record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		gid, isDel, err := decodeColdIdxOwnerVal(payload[off : off+vLen])
		if err != nil {
			return 0, err
		}
		off += vLen
		out.runItems.putBulk(ik, ep, gid, isDel)
	}
	out.runItems.rebuildSorted()

	// 'v' pointer-to-run
	if len(payload)-off < 4 {
		return 0, fmt.Errorf("%w: truncated run pointer count", ErrColdIndexCorrupt)
	}
	vCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range vCount {
		if len(payload)-off < 16+16+8+4 {
			return 0, fmt.Errorf("%w: truncated run pointer record header", ErrColdIndexCorrupt)
		}
		var vk ColdRunPtrKey
		copy(vk.PointerHash[:], payload[off:off+16])
		off += 16
		copy(vk.GroupID[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, fmt.Errorf("%w: truncated run pointer record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		isDel, err := decodeColdIdxPresenceVal(payload[off : off+vLen])
		if err != nil {
			return 0, err
		}
		off += vLen
		out.runPtrs.putBulk(vk, ep, struct{}{}, isDel)
	}
	out.runPtrs.rebuildSorted()

	// 'w' scope-ts-to-run
	if len(payload)-off < 4 {
		return 0, fmt.Errorf("%w: truncated run scope-ts count", ErrColdIndexCorrupt)
	}
	wCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range wCount {
		if len(payload)-off < 16+8+16+8+4 {
			return 0, fmt.Errorf("%w: truncated run scope-ts record header", ErrColdIndexCorrupt)
		}
		var wk ColdRunScopeTSKey
		copy(wk.ScopeL4[:], payload[off:off+16])
		off += 16
		wk.GroupTS = int64(binary.LittleEndian.Uint64(payload[off : off+8]))
		off += 8
		copy(wk.GroupID[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, fmt.Errorf("%w: truncated run scope-ts record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		isDel, err := decodeColdIdxPresenceVal(payload[off : off+vLen])
		if err != nil {
			return 0, err
		}
		off += vLen
		out.runScopeTS.putBulk(wk, ep, struct{}{}, isDel)
	}
	out.runScopeTS.rebuildSorted()

	// 'f' pending finalizes
	if len(payload)-off < 4 {
		return 0, fmt.Errorf("%w: truncated pending finalize count", ErrColdIndexCorrupt)
	}
	fCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range fCount {
		if len(payload)-off < 8+16+8+4 {
			return 0, fmt.Errorf("%w: truncated pending finalize record header", ErrColdIndexCorrupt)
		}
		var fk ColdPendingFinalizeKey
		fk.EnqueueLSN = binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		copy(fk.GroupID[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, fmt.Errorf("%w: truncated pending finalize record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		pf, isDel, err := decodeColdIdxPendingFinVal(fk.EnqueueLSN, fk.GroupID, ep, payload[off:off+vLen])
		if err != nil {
			return 0, err
		}
		off += vLen
		out.pendingFins.putBulk(fk, ep, pf, isDel)
	}
	out.pendingFins.rebuildSorted()

	// 'k' pending finalize reverse index
	if len(payload)-off < 4 {
		return 0, fmt.Errorf("%w: truncated pending finalize item count", ErrColdIndexCorrupt)
	}
	kCount := binary.LittleEndian.Uint32(payload[off : off+4])
	off += 4
	for range kCount {
		if len(payload)-off < 16+8+4 {
			return 0, fmt.Errorf("%w: truncated pending finalize item record header", ErrColdIndexCorrupt)
		}
		var ik queue.ItemKey
		copy(ik[:], payload[off:off+16])
		off += 16
		ep := binary.LittleEndian.Uint64(payload[off : off+8])
		off += 8
		vLenU := binary.LittleEndian.Uint32(payload[off : off+4])
		off += 4
		if uint64(vLenU) > uint64(len(payload)-off) {
			return 0, fmt.Errorf("%w: truncated pending finalize item record value", ErrColdIndexCorrupt)
		}
		vLen := int(vLenU)
		pf, isDel, err := decodeColdIdxPendingFinItemVal(ik, ep, payload[off:off+vLen])
		if err != nil {
			return 0, err
		}
		off += vLen
		out.pendingFinItems.putBulk(ik, ep, pf, isDel)
	}
	out.pendingFinItems.rebuildSorted()

	return off, nil
}

package engine

import (
	"bytes"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

type scopeKey struct {
	Level   uint8
	ScopeID [16]byte
}

type scopePriorityEntry struct {
	Priority uint16
	Version  uint64
	Explicit bool
}

type ckptScopePriority struct {
	Level    uint8
	ScopeID  [16]byte
	Pointer  queue.PointerKey
	Priority uint16
	Version  uint64
	Explicit bool
}

type ckptPausedScope struct {
	Level   uint8
	ScopeID [16]byte
	Paused  bool
	Version uint64
}

// scopeControl stores replicated hierarchical dispatch priorities and paused
// scopes (L1..L4 and Pointer overrides). All methods are 100% clockless.
//
// scopeControl.mu is a strict leaf RWMutex (never acquires any other lock).
type scopeControl struct {
	mu           sync.RWMutex
	hasAnyPrio   atomic.Bool
	hasPaused    atomic.Bool
	hasPauseVers atomic.Bool
	pausedCount  atomic.Int64

	scopePrios map[scopeKey]scopePriorityEntry
	ptrPrios   map[queue.PointerKey]scopePriorityEntry
	paused     map[scopeKey]struct{}
	pauseVers  map[scopeKey]uint64
}

func newScopeControl() *scopeControl {
	return &scopeControl{
		scopePrios: make(map[scopeKey]scopePriorityEntry),
		ptrPrios:   make(map[queue.PointerKey]scopePriorityEntry),
		paused:     make(map[scopeKey]struct{}),
		pauseVers:  make(map[scopeKey]uint64),
	}
}

func isValidScopeLevel(level uint8) bool {
	return level >= queue.ScopeLevelL1 && level <= queue.ScopeLevelL4
}

func isValidPriorityLevel(level uint8) bool {
	return level >= queue.ScopeLevelL1 && level <= queue.ScopeLevelPointer
}

func scopeIDForLevel(ptr queue.PointerKey, level uint8) [16]byte {
	switch level {
	case queue.ScopeLevelL1:
		return ptr.Scope.L1
	case queue.ScopeLevelL2:
		return ptr.Scope.L2
	case queue.ScopeLevelL3:
		return ptr.Scope.L3
	case queue.ScopeLevelL4:
		return ptr.Scope.L4
	default:
		return [16]byte{}
	}
}

func pointerMatchesScope(ptr queue.PointerKey, level uint8, scopeID [16]byte) bool {
	switch level {
	case queue.ScopeLevelL1:
		return ptr.Scope.L1 == scopeID
	case queue.ScopeLevelL2:
		return ptr.Scope.L2 == scopeID
	case queue.ScopeLevelL3:
		return ptr.Scope.L3 == scopeID
	case queue.ScopeLevelL4:
		return ptr.Scope.L4 == scopeID
	default:
		return false
	}
}

func pointerMatchesScopePath(ptr queue.PointerKey, scope queue.ScopePath, level uint8) bool {
	var zero [16]byte
	switch level {
	case queue.ScopeLevelL1:
		return ptr.Scope.L1 == scope.L1
	case queue.ScopeLevelL2:
		if ptr.Scope.L2 != scope.L2 {
			return false
		}
		return scope.L1 == zero || ptr.Scope.L1 == scope.L1
	case queue.ScopeLevelL3:
		if ptr.Scope.L3 != scope.L3 {
			return false
		}
		if scope.L1 != zero && ptr.Scope.L1 != scope.L1 {
			return false
		}
		return scope.L2 == zero || ptr.Scope.L2 == scope.L2
	case queue.ScopeLevelL4:
		if ptr.Scope.L4 != scope.L4 {
			return false
		}
		if scope.L1 != zero && ptr.Scope.L1 != scope.L1 {
			return false
		}
		if scope.L2 != zero && ptr.Scope.L2 != scope.L2 {
			return false
		}
		return scope.L3 == zero || ptr.Scope.L3 == scope.L3
	default:
		return false
	}
}

func priorityUpdateDecision(cur scopePriorityEntry, exists bool, priority uint16, version uint64, explicit bool) (apply bool, del bool, next scopePriorityEntry) {
	if priority == 0 {
		if !exists {
			if explicit && version > 0 {
				return true, false, scopePriorityEntry{
					Priority: 0,
					Version:  version,
					Explicit: true,
				}
			}
			return false, false, scopePriorityEntry{}
		}
		if explicit {
			if version > 0 {
				if version < cur.Version {
					return false, false, scopePriorityEntry{}
				}
				next = scopePriorityEntry{
					Priority: 0,
					Version:  version,
					Explicit: true,
				}
				if cur == next {
					return false, false, scopePriorityEntry{}
				}
				return true, false, next
			}
			// Unversioned explicit clear (version == 0) deletes unconditionally.
			return true, true, scopePriorityEntry{}
		}
		// Non-explicit clear: never drop a cleared explicit tombstone or
		// supersede a higher-version entry.
		if cur.Priority == 0 {
			return false, false, scopePriorityEntry{}
		}
		if (!cur.Explicit && (version == 0 || version >= cur.Version)) || (cur.Explicit && version > cur.Version) {
			return true, true, scopePriorityEntry{}
		}
		return false, false, scopePriorityEntry{}
	}
	if explicit {
		if exists && version != 0 && version < cur.Version {
			return false, false, scopePriorityEntry{}
		}
		next = scopePriorityEntry{
			Priority: priority,
			Version:  version,
			Explicit: true,
		}
		if exists && cur == next {
			return false, false, scopePriorityEntry{}
		}
		return true, false, next
	}
	// Non-explicit hint:
	// - Against an explicit entry (including a cleared explicit version tombstone),
	//   requires strictly higher version.
	// - Against a non-explicit entry, reject stale versions (version < cur.Version)
	//   and deduplicate identical (version == cur.Version && cur.Priority == priority).
	if exists && cur.Explicit && version <= cur.Version {
		return false, false, scopePriorityEntry{}
	}
	if exists && !cur.Explicit && (version < cur.Version || (version == cur.Version && cur.Priority == priority)) {
		return false, false, scopePriorityEntry{}
	}
	next = scopePriorityEntry{
		Priority: priority,
		Version:  version,
		Explicit: false,
	}
	return true, false, next
}

// NeedsPriorityMutation checks in ~5ns (under a leaf RLock) whether applying
// this priority update would change scopeControl state. Used by Enqueue for
// pre-stage deduplication so unchanged or superseded hints emit 0 WAL mutations.
func (sc *scopeControl) NeedsPriorityMutation(level uint8, scopeID [16]byte, ptr queue.PointerKey, priority uint16, version uint64, explicit bool) bool {
	var zeroScope [16]byte
	if !isValidPriorityLevel(level) || (level != queue.ScopeLevelPointer && scopeID == zeroScope) {
		return false
	}
	if !sc.hasAnyPrio.Load() {
		return priority > 0 || (explicit && version > 0)
	}
	sc.mu.RLock()
	var cur scopePriorityEntry
	var exists bool
	if level == queue.ScopeLevelPointer {
		cur, exists = sc.ptrPrios[ptr]
	} else {
		cur, exists = sc.scopePrios[scopeKey{Level: level, ScopeID: scopeID}]
	}
	sc.mu.RUnlock()
	apply, _, _ := priorityUpdateDecision(cur, exists, priority, version, explicit)
	return apply
}

// ApplySetPriority deterministically applies a priority override or hint.
func (sc *scopeControl) ApplySetPriority(level uint8, scopeID [16]byte, ptr queue.PointerKey, priority uint16, version uint64, explicit bool) bool {
	var zeroScope [16]byte
	if !isValidPriorityLevel(level) || (level != queue.ScopeLevelPointer && scopeID == zeroScope) {
		return false
	}
	sc.mu.Lock()
	var cur scopePriorityEntry
	var exists bool
	if level == queue.ScopeLevelPointer {
		cur, exists = sc.ptrPrios[ptr]
	} else {
		cur, exists = sc.scopePrios[scopeKey{Level: level, ScopeID: scopeID}]
	}
	apply, del, next := priorityUpdateDecision(cur, exists, priority, version, explicit)
	if !apply {
		sc.mu.Unlock()
		return false
	}
	if level == queue.ScopeLevelPointer {
		if del {
			delete(sc.ptrPrios, ptr)
		} else {
			sc.ptrPrios[ptr] = next
		}
	} else {
		k := scopeKey{Level: level, ScopeID: scopeID}
		if del {
			delete(sc.scopePrios, k)
		} else {
			sc.scopePrios[k] = next
		}
	}
	sc.hasAnyPrio.Store(len(sc.scopePrios) > 0 || len(sc.ptrPrios) > 0)
	sc.mu.Unlock()
	return true
}

// ResolvePriority resolves effective priority hierarchically:
// Pointer -> L4 -> L3 -> L2 -> L1 -> DefaultScopePriority (100).
func (sc *scopeControl) ResolvePriority(ptr queue.PointerKey) uint16 {
	if !sc.hasAnyPrio.Load() {
		return queue.DefaultScopePriority
	}
	var zeroScope [16]byte
	sc.mu.RLock()
	if e, ok := sc.ptrPrios[ptr]; ok && e.Priority > 0 {
		sc.mu.RUnlock()
		return e.Priority
	}
	if ptr.Scope.L4 != zeroScope {
		if e, ok := sc.scopePrios[scopeKey{Level: queue.ScopeLevelL4, ScopeID: ptr.Scope.L4}]; ok && e.Priority > 0 {
			sc.mu.RUnlock()
			return e.Priority
		}
	}
	if ptr.Scope.L3 != zeroScope {
		if e, ok := sc.scopePrios[scopeKey{Level: queue.ScopeLevelL3, ScopeID: ptr.Scope.L3}]; ok && e.Priority > 0 {
			sc.mu.RUnlock()
			return e.Priority
		}
	}
	if ptr.Scope.L2 != zeroScope {
		if e, ok := sc.scopePrios[scopeKey{Level: queue.ScopeLevelL2, ScopeID: ptr.Scope.L2}]; ok && e.Priority > 0 {
			sc.mu.RUnlock()
			return e.Priority
		}
	}
	if ptr.Scope.L1 != zeroScope {
		if e, ok := sc.scopePrios[scopeKey{Level: queue.ScopeLevelL1, ScopeID: ptr.Scope.L1}]; ok && e.Priority > 0 {
			sc.mu.RUnlock()
			return e.Priority
		}
	}
	sc.mu.RUnlock()
	return queue.DefaultScopePriority
}

// ResolveScopePriority resolves the scheduling priority for a specific hierarchy
// tier without downward leaf leakage:
//   - ScopeLevelL1: L1 -> DefaultScopePriority (never inspects L2/L3/L4/Pointer)
//   - ScopeLevelL2: L2 -> L1 -> DefaultScopePriority
//   - ScopeLevelL3: L3 -> L2 -> L1 -> DefaultScopePriority
//   - ScopeLevelL4: L4 -> L3 -> L2 -> L1 -> DefaultScopePriority
//   - Default: DefaultScopePriority (100).
func (sc *scopeControl) ResolveScopePriority(level uint8, scope queue.ScopePath) uint16 {
	if !sc.hasAnyPrio.Load() {
		return queue.DefaultScopePriority
	}
	var zeroScope [16]byte
	sc.mu.RLock()
	switch level {
	case queue.ScopeLevelL4:
		if scope.L4 != zeroScope {
			if e, ok := sc.scopePrios[scopeKey{Level: queue.ScopeLevelL4, ScopeID: scope.L4}]; ok && e.Priority > 0 {
				sc.mu.RUnlock()
				return e.Priority
			}
		}
		fallthrough
	case queue.ScopeLevelL3:
		if scope.L3 != zeroScope {
			if e, ok := sc.scopePrios[scopeKey{Level: queue.ScopeLevelL3, ScopeID: scope.L3}]; ok && e.Priority > 0 {
				sc.mu.RUnlock()
				return e.Priority
			}
		}
		fallthrough
	case queue.ScopeLevelL2:
		if scope.L2 != zeroScope {
			if e, ok := sc.scopePrios[scopeKey{Level: queue.ScopeLevelL2, ScopeID: scope.L2}]; ok && e.Priority > 0 {
				sc.mu.RUnlock()
				return e.Priority
			}
		}
		fallthrough
	case queue.ScopeLevelL1:
		if scope.L1 != zeroScope {
			if e, ok := sc.scopePrios[scopeKey{Level: queue.ScopeLevelL1, ScopeID: scope.L1}]; ok && e.Priority > 0 {
				sc.mu.RUnlock()
				return e.Priority
			}
		}
	}
	sc.mu.RUnlock()
	return queue.DefaultScopePriority
}

// Pause marks (level, scopeID) paused. When version > 0, stale updates with
// version < current version are ignored (LWW); version == 0 applies
// unconditionally. Returns true if it transitioned from unpaused to paused.
func (sc *scopeControl) Pause(level uint8, scopeID [16]byte, version uint64) bool {
	var zeroScope [16]byte
	if !isValidScopeLevel(level) || scopeID == zeroScope {
		return false
	}
	k := scopeKey{Level: level, ScopeID: scopeID}
	sc.mu.Lock()
	if version > 0 {
		if curVer := sc.pauseVers[k]; version < curVer {
			sc.mu.Unlock()
			return false
		}
		sc.pauseVers[k] = version
		sc.hasPauseVers.Store(true)
	}
	if _, exists := sc.paused[k]; exists {
		sc.mu.Unlock()
		return false
	}
	sc.paused[k] = struct{}{}
	sc.pausedCount.Store(int64(len(sc.paused)))
	sc.hasPaused.Store(true)
	sc.mu.Unlock()
	return true
}

// Unpause clears the paused flag for (level, scopeID). When version > 0, stale
// updates with version < current version are ignored (LWW); version == 0
// applies unconditionally. Returns true if it transitioned from paused to
// unpaused.
func (sc *scopeControl) Unpause(level uint8, scopeID [16]byte, version uint64) bool {
	var zeroScope [16]byte
	if !isValidScopeLevel(level) || scopeID == zeroScope {
		return false
	}
	k := scopeKey{Level: level, ScopeID: scopeID}
	sc.mu.Lock()
	if version > 0 {
		if curVer := sc.pauseVers[k]; version < curVer {
			sc.mu.Unlock()
			return false
		}
		sc.pauseVers[k] = version
		sc.hasPauseVers.Store(true)
	}
	if _, exists := sc.paused[k]; !exists {
		sc.mu.Unlock()
		return false
	}
	delete(sc.paused, k)
	sc.pausedCount.Store(int64(len(sc.paused)))
	sc.hasPaused.Store(len(sc.paused) > 0)
	sc.mu.Unlock()
	return true
}

// PausedCount returns the exact number of currently paused scopes in O(1).
func (sc *scopeControl) PausedCount() int64 {
	return sc.pausedCount.Load()
}

// IsScopePaused reports whether the exact (level, scopeID) is paused.
func (sc *scopeControl) IsScopePaused(level uint8, scopeID [16]byte) bool {
	var zeroScope [16]byte
	if !isValidScopeLevel(level) || scopeID == zeroScope || !sc.hasPaused.Load() {
		return false
	}
	sc.mu.RLock()
	_, ok := sc.paused[scopeKey{Level: level, ScopeID: scopeID}]
	sc.mu.RUnlock()
	return ok
}

// IsPointerPaused reports whether any non-zero ancestor scope (L1..L4) of ptr is paused.
// dedicated finalize pointers (FinalizeBucketID) are never paused so finished
// runs always release their manual semaphores even while their scope is paused.
func (sc *scopeControl) IsPointerPaused(ptr queue.PointerKey) bool {
	if queue.IsFinalizePointer(ptr) || !sc.hasPaused.Load() {
		return false
	}
	var zeroScope [16]byte
	sc.mu.RLock()
	if ptr.Scope.L4 != zeroScope {
		if _, ok := sc.paused[scopeKey{Level: queue.ScopeLevelL4, ScopeID: ptr.Scope.L4}]; ok {
			sc.mu.RUnlock()
			return true
		}
	}
	if ptr.Scope.L3 != zeroScope {
		if _, ok := sc.paused[scopeKey{Level: queue.ScopeLevelL3, ScopeID: ptr.Scope.L3}]; ok {
			sc.mu.RUnlock()
			return true
		}
	}
	if ptr.Scope.L2 != zeroScope {
		if _, ok := sc.paused[scopeKey{Level: queue.ScopeLevelL2, ScopeID: ptr.Scope.L2}]; ok {
			sc.mu.RUnlock()
			return true
		}
	}
	if ptr.Scope.L1 != zeroScope {
		if _, ok := sc.paused[scopeKey{Level: queue.ScopeLevelL1, ScopeID: ptr.Scope.L1}]; ok {
			sc.mu.RUnlock()
			return true
		}
	}
	sc.mu.RUnlock()
	return false
}

// SnapshotUnsorted returns unsorted copies of priorities and paused scopes so
// checkpoint capture can release Table.cmu before sorting via
// sortScopeControlSnapshot.
func (sc *scopeControl) SnapshotUnsorted() ([]ckptScopePriority, []ckptPausedScope) {
	if !sc.hasAnyPrio.Load() && !sc.hasPaused.Load() && !sc.hasPauseVers.Load() {
		return nil, nil
	}
	sc.mu.RLock()
	var prios []ckptScopePriority
	if len(sc.scopePrios) > 0 || len(sc.ptrPrios) > 0 {
		prios = make([]ckptScopePriority, 0, len(sc.scopePrios)+len(sc.ptrPrios))
		for k, v := range sc.scopePrios {
			prios = append(prios, ckptScopePriority{
				Level:    k.Level,
				ScopeID:  k.ScopeID,
				Priority: v.Priority,
				Version:  v.Version,
				Explicit: v.Explicit,
			})
		}
		for ptr, v := range sc.ptrPrios {
			prios = append(prios, ckptScopePriority{
				Level:    queue.ScopeLevelPointer,
				Pointer:  ptr,
				Priority: v.Priority,
				Version:  v.Version,
				Explicit: v.Explicit,
			})
		}
	}
	var paused []ckptPausedScope
	if len(sc.paused) > 0 || len(sc.pauseVers) > 0 {
		paused = make([]ckptPausedScope, 0, len(sc.paused)+len(sc.pauseVers))
		for k := range sc.paused {
			paused = append(paused, ckptPausedScope{
				Level:   k.Level,
				ScopeID: k.ScopeID,
				Paused:  true,
				Version: sc.pauseVers[k],
			})
		}
		for k, ver := range sc.pauseVers {
			if _, isPaused := sc.paused[k]; isPaused || ver == 0 {
				continue
			}
			paused = append(paused, ckptPausedScope{
				Level:   k.Level,
				ScopeID: k.ScopeID,
				Paused:  false,
				Version: ver,
			})
		}
	}
	sc.mu.RUnlock()
	return prios, paused
}

func sortScopeControlSnapshot(prios []ckptScopePriority, paused []ckptPausedScope) {
	if len(prios) > 1 {
		sort.Slice(prios, func(i, j int) bool {
			if prios[i].Level != prios[j].Level {
				return prios[i].Level < prios[j].Level
			}
			if prios[i].Level == queue.ScopeLevelPointer {
				var a, b [queue.PointerKeyWireLen]byte
				prios[i].Pointer.EncodeCanonical(&a)
				prios[j].Pointer.EncodeCanonical(&b)
				return bytes.Compare(a[:], b[:]) < 0
			}
			return bytes.Compare(prios[i].ScopeID[:], prios[j].ScopeID[:]) < 0
		})
	}
	if len(paused) > 1 {
		sort.Slice(paused, func(i, j int) bool {
			if paused[i].Level != paused[j].Level {
				return paused[i].Level < paused[j].Level
			}
			return bytes.Compare(paused[i].ScopeID[:], paused[j].ScopeID[:]) < 0
		})
	}
}

// Snapshot returns deterministic copies of priorities and paused scopes for 0x13 checkpoints.
func (sc *scopeControl) Snapshot() ([]ckptScopePriority, []ckptPausedScope) {
	prios, paused := sc.SnapshotUnsorted()
	sortScopeControlSnapshot(prios, paused)
	return prios, paused
}

// Restore loads priorities and paused scopes from a 0x13 checkpoint.
func (sc *scopeControl) Restore(prios []ckptScopePriority, paused []ckptPausedScope) {
	sc.mu.Lock()
	clear(sc.scopePrios)
	clear(sc.ptrPrios)
	clear(sc.paused)
	clear(sc.pauseVers)
	var zeroScope [16]byte
	for _, p := range prios {
		if !isValidPriorityLevel(p.Level) || (p.Priority == 0 && (!p.Explicit || p.Version == 0)) || (p.Level != queue.ScopeLevelPointer && p.ScopeID == zeroScope) {
			continue
		}
		ent := scopePriorityEntry{
			Priority: p.Priority,
			Version:  p.Version,
			Explicit: p.Explicit,
		}
		if p.Level == queue.ScopeLevelPointer {
			sc.ptrPrios[p.Pointer] = ent
		} else {
			sc.scopePrios[scopeKey{Level: p.Level, ScopeID: p.ScopeID}] = ent
		}
	}
	for _, ps := range paused {
		if !isValidScopeLevel(ps.Level) || ps.ScopeID == zeroScope {
			continue
		}
		k := scopeKey{Level: ps.Level, ScopeID: ps.ScopeID}
		if ps.Paused {
			sc.paused[k] = struct{}{}
		}
		if ps.Version > 0 {
			sc.pauseVers[k] = ps.Version
		}
	}
	sc.hasAnyPrio.Store(len(sc.scopePrios) > 0 || len(sc.ptrPrios) > 0)
	sc.pausedCount.Store(int64(len(sc.paused)))
	sc.hasPaused.Store(len(sc.paused) > 0)
	sc.hasPauseVers.Store(len(sc.pauseVers) > 0)
	sc.mu.Unlock()
}

// Clear resets all priority overrides and paused scopes.
func (sc *scopeControl) Clear() {
	sc.mu.Lock()
	clear(sc.scopePrios)
	clear(sc.ptrPrios)
	clear(sc.paused)
	clear(sc.pauseVers)
	sc.hasAnyPrio.Store(false)
	sc.pausedCount.Store(0)
	sc.hasPaused.Store(false)
	sc.hasPauseVers.Store(false)
	sc.mu.Unlock()
}

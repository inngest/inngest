package engine

import (
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
)

// pointerRegistry maintains the active PointerHash -> PointerKey and
// GroupScope (Scope.L4) -> set of PointerKeys indices behind a strict leaf
// RWMutex (QueuePtrRegistry) so both Table paths and coldqueue callbacks can
// resolve pointer identities without acquiring Table.trackerMu.
type pointerRegistry struct {
	mu          lockrank.RWMutex[lockrank.QueuePtrRegistry]
	ptrByHash   drainMap[coldqueue.PointerHash, queue.PointerKey]
	scopeToPtrs drainMap[[16]byte, *scopePointers]
}

// a scope with one queue does not need a map for its pointer.
type scopePointers struct {
	single queue.PointerKey
	extra  *scopePointersExtra
}

// a transient second queue needs one pointer.  allocating a full map
// for each pair forces every register and unregister cycle to rebuild it.
type scopePointersExtra struct {
	second queue.PointerKey
	many   *drainMap[queue.PointerKey, struct{}]
}

func newPointerRegistry() *pointerRegistry {
	return &pointerRegistry{}
}

// Register records ptr in both ptrByHash and scopeToPtrs[ptr.Scope.L4].
func (r *pointerRegistry) Register(ptr queue.PointerKey) {
	h := ptr.PointerHash()
	scope := ptr.Scope.L4
	r.mu.Lock()
	r.ptrByHash.put(h, ptr)
	set, _ := r.scopeToPtrs.get(scope)
	switch {
	case set == nil:
		r.scopeToPtrs.put(scope, &scopePointers{single: ptr})
	case set.extra == nil:
		if set.single != ptr {
			set.extra = &scopePointersExtra{second: ptr}
		}
	case set.extra.many != nil:
		set.extra.many.put(ptr, struct{}{})
	case ptr != set.single && ptr != set.extra.second:
		many := &drainMap[queue.PointerKey, struct{}]{}
		many.put(set.single, struct{}{})
		many.put(set.extra.second, struct{}{})
		many.put(ptr, struct{}{})
		set.extra.many = many
	}
	r.mu.Unlock()
}

// Unregister removes ptr from ptrByHash (only if currently mapped to ptr) and
// scopeToPtrs, pruning empty inner scope maps to prevent map leaks.
func (r *pointerRegistry) Unregister(ptr queue.PointerKey) {
	h := ptr.PointerHash()
	scope := ptr.Scope.L4
	r.mu.Lock()
	if cur, ok := r.ptrByHash.get(h); ok && cur == ptr {
		r.ptrByHash.remove(h)
	}
	if set, _ := r.scopeToPtrs.get(scope); set != nil {
		switch {
		case set.extra == nil:
			if set.single == ptr {
				r.scopeToPtrs.remove(scope)
			}
		case set.extra.many != nil:
			many := set.extra.many
			many.remove(ptr)
			// drainMap merges down to one leaf before the last pointer
			// remains.  release both allocations while the scope stays live.
			if many.count == 1 {
				for remaining := range many.entries {
					set.single = remaining
				}
				set.extra = nil
			}
		case set.single == ptr:
			set.single = set.extra.second
			set.extra = nil
		case set.extra.second == ptr:
			set.extra = nil
		}
	}
	r.mu.Unlock()
}

// Lookup resolves a PointerHash to its registered PointerKey.
func (r *pointerRegistry) Lookup(h coldqueue.PointerHash) (queue.PointerKey, bool) {
	r.mu.RLock()
	p, ok := r.ptrByHash.get(h)
	r.mu.RUnlock()
	return p, ok
}

// PointersByGroupScope returns a snapshot slice of all registered PointerKeys
// belonging to scope (Scope.L4).
func (r *pointerRegistry) PointersByGroupScope(scope [16]byte) []queue.PointerKey {
	r.mu.RLock()
	set, _ := r.scopeToPtrs.get(scope)
	if set == nil {
		r.mu.RUnlock()
		return nil
	}
	if set.extra == nil {
		ptr := set.single
		r.mu.RUnlock()
		return []queue.PointerKey{ptr}
	}
	if set.extra.many == nil {
		first, second := set.single, set.extra.second
		r.mu.RUnlock()
		return []queue.PointerKey{first, second}
	}
	out := set.extra.many.keys()
	r.mu.RUnlock()
	return out
}

// Clear removes all registered pointers.
func (r *pointerRegistry) Clear() {
	r.mu.Lock()
	r.ptrByHash = drainMap[coldqueue.PointerHash, queue.PointerKey]{}
	r.scopeToPtrs = drainMap[[16]byte, *scopePointers]{}
	r.mu.Unlock()
}

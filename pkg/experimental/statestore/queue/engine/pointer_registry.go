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
	ptrByHash   map[coldqueue.PointerHash]queue.PointerKey
	scopeToPtrs map[[16]byte]map[queue.PointerKey]struct{}
}

func newPointerRegistry() *pointerRegistry {
	return &pointerRegistry{
		ptrByHash:   make(map[coldqueue.PointerHash]queue.PointerKey),
		scopeToPtrs: make(map[[16]byte]map[queue.PointerKey]struct{}),
	}
}

// Register records ptr in both ptrByHash and scopeToPtrs[ptr.Scope.L4].
func (r *pointerRegistry) Register(ptr queue.PointerKey) {
	h := ptr.PointerHash()
	scope := ptr.Scope.L4
	r.mu.Lock()
	r.ptrByHash[h] = ptr
	set := r.scopeToPtrs[scope]
	if set == nil {
		set = make(map[queue.PointerKey]struct{})
		r.scopeToPtrs[scope] = set
	}
	set[ptr] = struct{}{}
	r.mu.Unlock()
}

// Unregister removes ptr from ptrByHash (only if currently mapped to ptr) and
// scopeToPtrs, pruning empty inner scope maps to prevent map leaks.
func (r *pointerRegistry) Unregister(ptr queue.PointerKey) {
	h := ptr.PointerHash()
	scope := ptr.Scope.L4
	r.mu.Lock()
	if cur, ok := r.ptrByHash[h]; ok && cur == ptr {
		delete(r.ptrByHash, h)
	}
	if set := r.scopeToPtrs[scope]; set != nil {
		delete(set, ptr)
		if len(set) == 0 {
			delete(r.scopeToPtrs, scope)
		}
	}
	r.mu.Unlock()
}

// Lookup resolves a PointerHash to its registered PointerKey.
func (r *pointerRegistry) Lookup(h coldqueue.PointerHash) (queue.PointerKey, bool) {
	r.mu.RLock()
	p, ok := r.ptrByHash[h]
	r.mu.RUnlock()
	return p, ok
}

// PointersByGroupScope returns a snapshot slice of all registered PointerKeys
// belonging to scope (Scope.L4).
func (r *pointerRegistry) PointersByGroupScope(scope [16]byte) []queue.PointerKey {
	r.mu.RLock()
	set := r.scopeToPtrs[scope]
	if len(set) == 0 {
		r.mu.RUnlock()
		return nil
	}
	out := make([]queue.PointerKey, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	r.mu.RUnlock()
	return out
}

// Clear removes all registered pointers.
func (r *pointerRegistry) Clear() {
	r.mu.Lock()
	clear(r.ptrByHash)
	clear(r.scopeToPtrs)
	r.mu.Unlock()
}

package engine

import "github.com/inngest/inngest/pkg/experimental/statestore/queue"

// LeaseScope returns the scope before an ack or requeue removes the lease.
// a stale token must not attribute the RPC to a later lease of the same item.
func (t *Table) LeaseScope(key queue.ItemKey, token uint64) queue.ScopePath {
	var scope queue.ScopePath
	t.inProg.WithValidatedEntry(key, token, func(e InProgEntry) {
		scope = e.Pointer.Scope
	})
	return scope
}

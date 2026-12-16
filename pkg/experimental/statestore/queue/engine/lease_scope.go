package engine

import (
	"context"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// LeaseScope returns the scope before an ack or requeue removes the lease.
// a stale token must not attribute the RPC to a later lease of the same item.
func (t *Table) LeaseScope(key queue.ItemKey, token uint64) queue.ScopePath {
	var scope queue.ScopePath
	t.inProg.WithValidatedEntry(key, token, func(e InProgEntry) {
		scope = e.Pointer.Scope
	})
	return scope
}

// ConfirmLeaseWithExpiryAndScope confirms a lease and returns its validated
// scope from the same inProg lookup, avoiding a second inProgStore.mu lock.
func (t *Table) ConfirmLeaseWithExpiryAndScope(ctx context.Context, req queue.ConfirmLeaseReq) (int64, queue.ScopePath, error) {
	var scope queue.ScopePath
	expMS, err := t.confirmLeaseWithExpiry(ctx, req, &scope)
	return expMS, scope, err
}

// ExtendLeaseWithExpiryAndScope extends a lease and returns its validated
// scope from the same inProg lookup, avoiding a second inProgStore.mu lock.
func (t *Table) ExtendLeaseWithExpiryAndScope(ctx context.Context, req queue.ExtendLeaseReq) (int64, queue.ScopePath, error) {
	var scope queue.ScopePath
	expMS, err := t.extendLeaseWithExpiry(ctx, req, &scope)
	return expMS, scope, err
}

// AckLeaseWithScope acknowledges a lease and returns its validated scope from
// the same inProg lookup, avoiding a second inProgStore.mu lock.
func (t *Table) AckLeaseWithScope(ctx context.Context, req queue.AckLeaseReq) (queue.ScopePath, error) {
	var scope queue.ScopePath
	err := t.ackLease(ctx, req, &scope)
	return scope, err
}

// RequeueWithScope requeues a leased item and returns its validated scope from
// the same inProg lookup, avoiding a second inProgStore.mu lock.
func (t *Table) RequeueWithScope(ctx context.Context, req queue.RequeueReq) (queue.ScopePath, error) {
	var scope queue.ScopePath
	err := t.requeue(ctx, req, &scope)
	return scope, err
}

// CommitLeaseWithScope atomically acknowledges a lease and enqueues successors,
// returning the validated lease scope from the same inProg lookup.
func (t *Table) CommitLeaseWithScope(ctx context.Context, req queue.CommitLeaseReq) ([]queue.EnqueueResp, queue.ScopePath, error) {
	var scope queue.ScopePath
	res, err := t.commitLease(ctx, req, &scope)
	return res, scope, err
}

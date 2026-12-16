package engine

import (
	"context"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

func TestLeaseOpsWithScopeReturnValidatedScope(t *testing.T) {
	ctx := context.Background()
	tbl, _, clk, _, _ := newTestTable(t)
	ptr := makePtr(31, 7, 3100)
	now := clk.NowMS()

	enqueueAndClaim := func(itemID string, seq uint64, provisional bool) queue.ClaimedItem {
		t.Helper()
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(itemID),
			GroupID: makeGroupIDWithTS(now, seq),
			AtMS:    now,
			Payload: []byte("p"),
		})
		require.NoError(t, err)
		claim, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    1,
			Provisional: provisional,
		})
		require.NoError(t, err)
		require.Len(t, claim.Items, 1)
		return claim.Items[0]
	}

	// Confirm, Extend, and Ack return the validated pointer scope; stale tokens
	// return a zero ScopePath.
	it1 := enqueueAndClaim("item-1", 1, true)
	_, scope, err := tbl.ConfirmLeaseWithExpiryAndScope(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: it1.ItemIDHash,
		LeaseToken: it1.LeaseToken + 1,
	})
	require.ErrorIs(t, err, queue.ErrInvalidLease)
	require.Equal(t, queue.ScopePath{}, scope)

	_, scope, err = tbl.ConfirmLeaseWithExpiryAndScope(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: it1.ItemIDHash,
		LeaseToken: it1.LeaseToken,
	})
	require.NoError(t, err)
	require.Equal(t, ptr.Scope, scope)

	_, scope, err = tbl.ExtendLeaseWithExpiryAndScope(ctx, queue.ExtendLeaseReq{
		ItemIDHash:    it1.ItemIDHash,
		LeaseToken:    it1.LeaseToken,
		NewLeaseTTLMS: 5_000,
	})
	require.NoError(t, err)
	require.Equal(t, ptr.Scope, scope)

	scope, err = tbl.AckLeaseWithScope(ctx, queue.AckLeaseReq{
		ItemIDHash: it1.ItemIDHash,
		LeaseToken: it1.LeaseToken + 1,
	})
	require.ErrorIs(t, err, queue.ErrInvalidLease)
	require.Equal(t, queue.ScopePath{}, scope)

	scope, err = tbl.AckLeaseWithScope(ctx, queue.AckLeaseReq{
		ItemIDHash: it1.ItemIDHash,
		LeaseToken: it1.LeaseToken,
	})
	require.NoError(t, err)
	require.Equal(t, ptr.Scope, scope)

	// Requeue returns the validated scope and rejects stale tokens with zero scope.
	it2 := enqueueAndClaim("item-2", 2, false)
	scope, err = tbl.RequeueWithScope(ctx, queue.RequeueReq{
		ItemIDHash: it2.ItemIDHash,
		LeaseToken: it2.LeaseToken + 1,
		NewAtMS:    now,
	})
	require.ErrorIs(t, err, queue.ErrInvalidLease)
	require.Equal(t, queue.ScopePath{}, scope)

	scope, err = tbl.RequeueWithScope(ctx, queue.RequeueReq{
		ItemIDHash: it2.ItemIDHash,
		LeaseToken: it2.LeaseToken,
		NewAtMS:    now,
	})
	require.NoError(t, err)
	require.Equal(t, ptr.Scope, scope)

	// CommitLease returns the validated scope of the acked item.
	claim, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 1})
	require.NoError(t, err)
	require.Len(t, claim.Items, 1)
	it2Reclaimed := claim.Items[0]

	_, scope, err = tbl.CommitLeaseWithScope(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{
			ItemIDHash: it2Reclaimed.ItemIDHash,
			LeaseToken: it2Reclaimed.LeaseToken + 1,
		},
	})
	require.ErrorIs(t, err, queue.ErrInvalidLease)
	require.Equal(t, queue.ScopePath{}, scope)

	_, scope, err = tbl.CommitLeaseWithScope(ctx, queue.CommitLeaseReq{
		Ack: queue.AckLeaseReq{
			ItemIDHash: it2Reclaimed.ItemIDHash,
			LeaseToken: it2Reclaimed.LeaseToken,
		},
	})
	require.NoError(t, err)
	require.Equal(t, ptr.Scope, scope)
}

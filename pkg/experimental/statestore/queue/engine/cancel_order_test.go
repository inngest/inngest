package engine

import (
	"context"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

func TestPendingCancellationSurvivesTombstoneGC(t *testing.T) {
	ctx := context.Background()
	for _, source := range []string{"local", "replicated", "truncated"} {
		t.Run(source, func(t *testing.T) {
			tbl, log, clk, _, _ := newTestTable(t)
			log.AutoCommit = false
			gid := makeGroupIDWithTS(clk.NowMS(), 12)
			ptr := makePtr(2, 0, 2001)
			if source == "replicated" {
				payload := AppendMutation(nil, &Mutation{Op: OpCancelGroup, GroupID: gid})
				require.NoError(t, tbl.AddReplicated(1, payload))
				log.SetBaseLSN(1)
			} else {
				require.NoError(t, tbl.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid, GroupScope: ptr.Scope.L4}))
			}
			if source == "truncated" {
				require.NoError(t, log.TruncateToStrict(0))
			}

			// the cancel has a WAL position but no tombstone yet.  the next
			// enqueue must carry its decision even if apply runs much later.
			item := queue.EnqueueReq{Pointer: ptr, GroupID: gid, ItemID: []byte("pending"), AtMS: clk.NowMS()}
			res, err := tbl.Enqueue(ctx, item)
			require.NoError(t, err)
			if source == "truncated" {
				require.Equal(t, uint64(1), res.LSN)
				log.CommitUpTo(1, true)
				_, err = tbl.GetItem(ctx, res.ItemIDHash)
				require.NoError(t, err)
				return
			}
			require.Equal(t, uint64(2), res.LSN)
			log.CommitUpTo(1, true)
			require.Equal(t, uint64(1), tbl.AppliedLSN())
			require.Equal(t, 1, tbl.tombstones.GC(0, 2, 0))
			log.CommitUpTo(2, true)
			require.Equal(t, uint64(2), tbl.AppliedLSN())
			_, err = tbl.GetItem(ctx, res.ItemIDHash)
			require.ErrorIs(t, err, queue.ErrNotFound)

			// collection allows a new request after the cancel has applied.
			log.AutoCommit = true
			res, err = tbl.Enqueue(ctx, item)
			require.NoError(t, err)
			_, err = tbl.GetItem(ctx, res.ItemIDHash)
			require.NoError(t, err)
		})
	}
}

func TestMovedItemAfterFollowerCheckpoint(t *testing.T) {
	ctx := context.Background()
	leader, log, clk, _, _ := newTestTable(t)
	src := makePtr(1, 1, 500)
	dst := src
	dst.BucketID++
	now := clk.NowMS()
	item := queue.EnqueueReq{
		Pointer: src, GroupID: makeGroupIDWithTS(now, 12),
		ItemID: []byte("moved"), Payload: []byte("first"), AtMS: now,
	}
	res, err := leader.Enqueue(ctx, item)
	require.NoError(t, err)
	require.NoError(t, leader.CancelPointer(ctx, dst))
	require.Equal(t, 1, leader.tombstones.GC(0, log.LastLSN()+1, 0))
	claim, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: src, MaxItems: 1, ClientID: "worker"})
	require.NoError(t, err)
	require.Len(t, claim.Items, 1)
	require.NoError(t, leader.Requeue(ctx, queue.RequeueReq{
		ItemIDHash: res.ItemIDHash, LeaseToken: claim.Items[0].LeaseToken,
		NewPointer: &dst, NewAtMS: now + 1000, ClientID: "worker",
	}))
	item.Pointer = dst
	item.ItemID = []byte("earlier")
	_, err = leader.Enqueue(ctx, item)
	require.NoError(t, err)

	// the follower still needs the cancel to hide older cold copies.  the
	// checkpoint must keep both the new pointer and the original item order.
	idx := NewMemColdIndex()
	t.Cleanup(func() { require.NoError(t, idx.Close()) })
	follower, followerLog, _, _, _ := newTestTable(t, func(opts *TableOptions) {
		opts.ColdIndex = idx
		opts.MaxKHot = 1
		opts.MinKHot = 1
	})
	for _, rec := range log.RecordsAfter(0) {
		require.NoError(t, follower.AddReplicated(rec.LSN, rec.Payload))
		follower.SetPersistedCommitLSN(rec.LSN)
		follower.AdvanceCommit(rec.LSN)
		require.Equal(t, rec.LSN, follower.AppliedLSN())
	}
	ckpt, wrote, err := follower.SpillAndCheckpoint(ctx, log.LastLSN())
	require.NoError(t, err)
	require.True(t, wrote)
	require.EqualValues(t, 1, follower.Stats().ColdItemCount)
	require.NoError(t, follower.RestoreFromCheckpoint(ckpt))
	followerLog.SetBaseLSN(ckpt.CheckpointLSN)
	_, retained := follower.tombstones.IsPointerCanceled(dst.PointerHash())
	require.True(t, retained)
	got, err := follower.GetItem(ctx, res.ItemIDHash)
	require.NoError(t, err)
	require.Equal(t, res.LSN, got.EnqueueLSN)
	require.Equal(t, dst, got.Pointer)
	require.Equal(t, []byte("first"), got.Payload)
	item.ItemID = []byte("after-checkpoint")
	_, err = follower.Enqueue(ctx, item)
	require.NoError(t, err)
	require.NoError(t, follower.CancelPointer(ctx, dst))
	_, err = follower.GetItem(ctx, res.ItemIDHash)
	require.ErrorIs(t, err, queue.ErrNotFound)
	_, err = follower.Enqueue(ctx, item)
	require.ErrorIs(t, err, queue.ErrCanceled)
}

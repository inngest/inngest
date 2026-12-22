package cluster

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

// TestQueueV2StepDownNeverAcksUnreplicatedMutation stages one mutation on a
// primary whose followers get no records, then moves the primary role to a
// follower.  a mutation that reported success must be visible on the new
// primary.
func TestQueueV2StepDownNeverAcksUnreplicatedMutation(t *testing.T) {
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 1,
		queuePartCount: 1,
		rf:             3,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	tbl := tc.coord.Table()
	sid := tbl.QueueShardIDs[0]
	scope := findQueueScopeForPartition(t, tbl, tbl.PartitionsForGroup(sid)[0].PartitionID, 0x77)

	// followers drop the batches of dropTerm.
	var dropTerm atomic.Uint64
	tc.handlerMu.Lock()
	for _, nid := range tc.nodeOrder {
		orig := tc.handlers[nid]
		tc.handlers[nid] = func(hctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if term := dropTerm.Load(); term != 0 && msgID == MsgReplBatch {
				if msg, err := DecodeReplBatch(payload); err == nil && msg.ShardID == sid && msg.Term == term {
					return 0, nil, ErrPeerUnavailable
				}
			}
			return orig(hctx, msgID, payload)
		}
	}
	tc.handlerMu.Unlock()

	client := tc.client
	const requeueDelayMS = 900_000
	cases := []struct {
		name   string
		leased bool
		op     func(item stqueue.ClaimedItem) error
		// applied reports if the new primary contains the result of op.
		applied func(item stqueue.StoredItem, exists bool) bool
	}{
		{
			name:   "ack",
			leased: true,
			op: func(it stqueue.ClaimedItem) error {
				return client.QueueAckLease(ctx, stqueue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "w",
				})
			},
			applied: func(_ stqueue.StoredItem, exists bool) bool { return !exists },
		},
		{
			name:   "requeue",
			leased: true,
			op: func(it stqueue.ClaimedItem) error {
				return client.QueueRequeue(ctx, stqueue.RequeueReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					NewAtMS:    it.AtMS + requeueDelayMS,
					ClientID:   "w",
				})
			},
			applied: func(item stqueue.StoredItem, exists bool) bool { return exists && !item.InProgress },
		},
		{
			name: "cancel_group",
			op: func(it stqueue.ClaimedItem) error {
				return client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{GroupID: it.GroupID, GroupScope: scope})
			},
			applied: func(_ stqueue.StoredItem, exists bool) bool { return !exists },
		},
		{
			name: "delete_by_id",
			op: func(it stqueue.ClaimedItem) error {
				return client.QueueMutateItemByID(ctx, stqueue.MutateItemByIDReq{
					ItemIDHash: it.ItemIDHash,
					GroupScope: scope,
					Delete:     true,
				})
			},
			applied: func(_ stqueue.StoredItem, exists bool) bool { return !exists },
		},
		{
			name: "enqueue",
			op: func(it stqueue.ClaimedItem) error {
				_, err := client.QueueEnqueue(ctx, stqueue.EnqueueReq{
					Pointer: it.Pointer,
					ItemID:  []byte("late"),
					GroupID: it.GroupID,
					AtMS:    it.AtMS,
					Payload: []byte("p"),
				})
				return err
			},
			applied: func(_ stqueue.StoredItem, exists bool) bool { return exists },
		},
	}

	for i, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			queueTCPWaitUntil(t, 20*time.Second, "all replicas in sync", func() bool {
				sr, _ := tc.coord.Table().Shard(sid)
				return sr.Primary != "" && len(sr.InSync) == 3 && sr.MinCommittedTerm == sr.Term
			})
			item := stqueue.ClaimedItem{
				Pointer: makeQueuePointerForGroup(scope, uint64(i+1), 1),
				GroupID: makeQueueV2Scope16(0x7700, uint64(i+1)),
				AtMS:    tc.clk.NowMS(),
			}
			resp, err := client.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: item.Pointer,
				ItemID:  []byte(tt.name),
				GroupID: item.GroupID,
				AtMS:    item.AtMS,
				Payload: []byte("p"),
			})
			require.NoError(t, err)
			item.ItemIDHash = resp.ItemIDHash
			key := resp.ItemIDHash
			if tt.name == "enqueue" {
				key = stqueue.HashItemID([]byte("late"))
			}
			if tt.leased {
				claimed, err := client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
					Pointer:    item.Pointer,
					MaxItems:   1,
					LeaseTTLMS: 600_000,
					ClientID:   "w",
				})
				require.NoError(t, err)
				require.Len(t, claimed.Items, 1)
				item = claimed.Items[0]
			}

			sr, _ := tc.coord.Table().Shard(sid)
			oldPrimary, oldTerm := sr.Primary, sr.Term
			oldGroup := tc.nodes[oldPrimary].QueueGroup(sid)
			durable := oldGroup.DurableLSN()
			dropTerm.Store(oldTerm)
			opErr := make(chan error, 1)
			go func() { opErr <- tt.op(item) }()
			queueTCPWaitUntil(t, 5*time.Second, "the mutation is in the WAL of the old primary", func() bool {
				return oldGroup.DurableLSN() > durable
			})

			cur := tc.coord.Table()
			sr, _ = cur.Shard(sid)
			newPrimary := ""
			for _, nid := range sr.InSync {
				if nid != oldPrimary {
					newPrimary = nid
				}
			}
			require.NotEmpty(t, newPrimary)
			_, err = tc.coord.Propose(ctx, Command{
				Type:            CmdTransferPrimary,
				ShardID:         sid,
				ExpectedEpoch:   sr.Epoch,
				ExpectedTerm:    sr.Term,
				ProposerNodeID:  oldPrimary,
				ProposerBootID:  cur.Nodes[oldPrimary].BootID,
				CandidateBootID: cur.Nodes[newPrimary].BootID,
				FromNode:        oldPrimary,
				ToNode:          newPrimary,
			})
			require.NoError(t, err)

			err = <-opErr
			t.Logf("result across the step down: %v", err)
			stored, getErr := client.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: key, GroupScope: scope})
			if getErr != nil {
				require.ErrorIs(t, getErr, stqueue.ErrNotFound)
			}
			if err == nil {
				require.True(t, tt.applied(stored, getErr == nil), "the new primary does not contain an acked mutation")
			}
			dropTerm.Store(0)
		})
	}
}

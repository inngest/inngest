package cluster

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

// TestQueueCancelGroupCoversAllPartitionsOnOneShard cancels a run whose scopes
// are in two partitions of the same shard.
func TestQueueCancelGroupCoversAllPartitionsOnOneShard(t *testing.T) {
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 2,
		queuePartCount: 4,
		rf:             3,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	tbl := tc.coord.Table()
	g1 := tbl.QueueShardIDs[0]
	parts := tbl.PartitionsForGroup(g1)
	require.Len(t, parts, 2)
	scopeA := findQueueScopeForPartition(t, tbl, parts[0].PartitionID, 0x11)
	scopeB := findQueueScopeForPartition(t, tbl, parts[1].PartitionID, 0x22)

	// answer one CancelGroup RPC for partition B with ErrWrongShard when armed.
	var wrongShardForB atomic.Bool
	var rpcs atomic.Int64
	tc.handlerMu.Lock()
	for _, nid := range tc.nodeOrder {
		orig := tc.handlers[nid]
		tc.handlers[nid] = func(hctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == MsgQueueCancelGroup {
				rpcs.Add(1)
				req, err := DecodeQueueCancelGroupReq(payload)
				if err == nil && req.Header.PartitionID == parts[1].PartitionID && wrongShardForB.CompareAndSwap(true, false) {
					b, encErr := EncodeQueueCancelGroupResp(QueueCancelGroupResp{Err: EncodeWireError(ErrWrongShard)})
					return msgID, b, encErr
				}
			}
			return orig(hctx, msgID, payload)
		}
	}
	tc.handlerMu.Unlock()

	for i, wrongShard := range []bool{false, true} {
		name := "direct"
		if wrongShard {
			name = "one_partition_rerouted"
		}
		t.Run(name, func(t *testing.T) {
			run := makeQueueV2Scope16(0x9912, uint64(7+i))
			for _, sc := range [][16]byte{scopeA, scopeB} {
				_, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
					Pointer: makeQueuePointerForGroup(sc, 1, 1),
					ItemID:  []byte{'c', byte('0' + i), sc[0], sc[15]},
					GroupID: run,
					AtMS:    tc.clk.NowMS(),
					Payload: []byte("p"),
				})
				require.NoError(t, err)
			}
			rpcs.Store(0)
			wrongShardForB.Store(wrongShard)
			require.NoError(t, tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
				GroupID:          run,
				GroupScope:       scopeA,
				ExtraGroupScopes: [][16]byte{scopeB, scopeA},
			}))
			require.False(t, wrongShardForB.Load(), "the injected reroute must have run")
			if !wrongShard {
				require.EqualValues(t, 2, rpcs.Load(), "one RPC for each distinct partition")
			}
			for _, sc := range [][16]byte{scopeA, scopeB} {
				left, err := tc.client.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{GroupID: run, GroupScope: sc})
				require.NoError(t, err)
				require.Empty(t, left.Items, "a job of the canceled run is still queued")
			}
		})
	}
}

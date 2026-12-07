package cluster_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// bootMismatchReplicator starts a primary whose table names BootID "b-table"
// for node-2 while node-2 acks with BootID "b-ack".  it returns after the
// first idle boot probe to node-2 completes.  probes counts the batches to
// node-2 that have no records.
func bootMismatchReplicator(t *testing.T) (rep *cluster.Replicator, tail *cluster.Tail, probes *atomic.Int64) {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	mt := cluster.NewMemTransport(clk)
	const shardID = uint32(1)
	follower := cluster.NewFollower(shardID, nil, clk)
	follower.UpdateMembership(1, 1)
	probes = &atomic.Int64{}
	mt.Register("node-2", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID != cluster.MsgReplBatch {
			return 0, nil, cluster.ErrInvalidMessage
		}
		batch, err := cluster.DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		if len(batch.Records) == 0 {
			probes.Add(1)
		}
		ack := follower.HandleBatch(batch)
		ack.BootID = "b-ack"
		return cluster.MsgReplAck, cluster.EncodeReplAck(ack), nil
	})
	tail = cluster.NewTail(0, 0)
	rep = cluster.NewReplicator(cluster.ReplicatorConfig{
		ShardID:   shardID,
		NodeID:    "node-1",
		Epoch:     1,
		Term:      1,
		Replicas:  []string{"node-1", "node-2"},
		InSync:    []string{"node-1", "node-2"},
		Clock:     clk,
		Transport: mt,
		Tail:      tail,
		PeerBootID: func(string) string {
			return "b-table"
		},
	})
	t.Cleanup(rep.Stop)
	require.Eventually(t, func() bool {
		return probes.Load() > 0
	}, 5*time.Second, time.Millisecond, "first boot probe to node-2")
	return rep, tail, probes
}

// a write must reach a follower whose acks name another BootID than the
// table.  the sim clock does not move, so a write that waits for the retry
// backoff timer never commits.
func TestBootIDMismatchWriteWakesPeer(t *testing.T) {
	rep, tail, _ := bootMismatchReplicator(t)

	rec := makeTestWALRec(1, 1, 1, 0, []byte("x"))
	tail.Append(rec)
	rep.SetHeadLSN(1)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, rep.WaitCommitted(ctx, 1), "write to a peer with a BootID mismatch must commit without a clock advance")
}

// FlushPeers wakes the peer on each probe ack while the BootIDs differ.  the
// sim clock does not move, so the primary must not send a second probe
// inside the minimum gap.  without the gap it sends probes without a pause
// until the FlushPeers context ends.
func TestBootIDMismatchProbesPacedDuringFlushPeers(t *testing.T) {
	rep, _, probes := bootMismatchReplicator(t)

	before := probes.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := rep.FlushPeers(ctx)
	require.ErrorIs(t, err, context.DeadlineExceeded, "FlushPeers must wait for an ack from the BootID in the table")
	require.LessOrEqual(t, probes.Load()-before, int64(1), "boot probes sent while FlushPeers waits")
}

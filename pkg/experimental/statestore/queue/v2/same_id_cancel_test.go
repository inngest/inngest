package queuev2

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
)

// an item is canceled, enqueued again with the same ID and due time, and
// canceled again before the second version reaches the index.  no replica may
// deliver either version, and the pointer must still deliver its other jobs.
func TestCanceledItemStaysGoneAfterSameIDEnqueue(t *testing.T) {
	ctx := context.Background()
	for _, side := range []string{"primary", "follower"} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restart=%v", side, restart), func(t *testing.T) {
				var envs []partition.MutationEnvelope
				pri := newTestReplica(t, 51, nil, 1, 1, RolePrimary, func(c *Config) {
					c.OnEnvelope = func(env partition.MutationEnvelope) error {
						envs = append(envs, env)
						return nil
					}
				})
				rep, role := pri, RolePrimary
				if side == "follower" {
					rep, role = newTestReplica(t, 52, pri.clk, 1, 1, RoleFollower, nil), RoleFollower
				}
				applied := 0
				replicate := func() {
					if rep != pri {
						for _, env := range envs[applied:] {
							require.NoError(t, rep.part.ApplyEnvelope(ctx, env))
						}
					}
					applied = len(envs)
				}
				// a checkpoint writes the pending items to the index.
				gc := func(checkpoint bool) {
					for range 4 {
						pri.clk.Advance(61 * time.Second)
						if checkpoint {
							_, err := rep.part.Checkpoint(ctx)
							require.NoError(t, err)
						}
						_, err := rep.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{
							SealIdleAge:     time.Second,
							RelocateIdleAge: time.Second,
						})
						require.NoError(t, err)
					}
				}
				ptr := makePtr(31, 31, 1)
				now := pri.clk.NowMS()
				enqueue := func(id string, group uint64, atMS int64) [16]byte {
					gid := makeGroupID(now, group)
					_, err := pri.part.Enqueue(ctx, queue.EnqueueReq{
						Pointer: ptr,
						ItemID:  []byte(id),
						GroupID: gid,
						AtMS:    atMS,
						Payload: []byte(id),
					})
					require.NoError(t, err)
					replicate()
					return gid
				}
				cancel := func(gid [16]byte) {
					require.NoError(t, pri.part.CancelGroup(ctx, queue.CancelGroupReq{GroupID: gid}))
					replicate()
				}
				dueAt := now + 3_600_000
				// this job stays in memory and keeps the pointer.
				enqueue("hot", 1, now+1000)
				first := enqueue("job", 2, dueAt)
				require.NoError(t, rep.cstore.FlushAndSeal(ctx))
				_, err := rep.cstore.FlushPendingSST(ctx)
				require.NoError(t, err)
				cancel(first)
				second := enqueue("job", 3, dueAt)
				gc(false)
				cancel(second)
				// the partition has no cold job now, so the checkpoint drops the
				// cancel records.
				gc(true)
				enqueue("late", 4, dueAt+1000)
				if restart {
					require.NoError(t, rep.cstore.FlushIndex(ctx))
					rep.crashAndReopen(t, 1, 1, role, nil)
					for _, env := range envs {
						require.NoError(t, rep.part.ApplyEnvelopeForRecovery(ctx, env))
					}
				}
				if side == "follower" {
					rep.part.SetRole(RolePrimary)
				}
				pri.clk.Advance(2 * time.Hour)
				resp, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:  ptr,
					MaxItems: 10,
				})
				require.NoError(t, err)
				var got []string
				for _, it := range resp.Items {
					got = append(got, string(it.Payload))
				}
				require.Equal(t, []string{"hot", "late"}, got)
				require.Zero(t, rep.part.coldSegmentMissing.Load())
			})
		}
	}
}

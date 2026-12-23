package cluster

import (
	"context"
	"fmt"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// a cold fsync fails, the process stops, and the next process saves a checkpoint
// that covers every job.  a power loss after that checkpoint must lose no job.
func TestQueueGroupKeepsJobsAfterFailedColdFsyncAndPowerLoss(t *testing.T) {
	for _, kill := range []bool{false, true} {
		t.Run(fmt.Sprintf("kill=%v", kill), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			clk := sim.NewSimClock(time.Unix(1_767_300_000, 0))
			backing := newTestQGroupBacking(9351)
			opts := testQGroupOpts{directColdLeadMS: 60_000}
			const partID partition.PartitionID = 402
			const ep partition.OwnershipEpoch = 1
			open := func() *testQGroupNode {
				node := openTestQGroupNode(t, 935, "n1", clk, backing, opts)
				node.group.MarkCPActivated(partID, ep)
				return node
			}
			node := openTestQGroupNode(t, 935, "n1", clk, backing, opts)
			require.NoError(t, node.group.InitPartition(ctx, partID, ep))
			node.group.MarkCPActivated(partID, ep)
			coldFS := backing.coldFSMap[partID].(*spyColdLogFS).inner
			disks := []*sim.SimFS{coldFS, backing.walFS.(*sim.SimFS), backing.metaFS.(*sim.SimFS)}

			// the jobs are due after directColdLeadMS, so each one goes to coldlog.
			ptr := makeTestPtr(142, 1)
			dueMS := clk.NowMS() + 600_000
			enqueue := func(from, to int) {
				for i := from; i < to; i++ {
					_, err := node.group.Enqueue(ctx, partID, ep,
						makeTestEnqueueReq(ptr, fmt.Sprintf("job-%02d", i), dueMS, []byte(fmt.Sprintf("p-%02d", i))))
					require.NoError(t, err)
				}
			}
			enqueue(0, 5)
			_, err := node.group.Checkpoint(ctx)
			require.NoError(t, err)

			enqueue(5, 10)
			coldFS.InjectSyncError(syscall.ENOSPC, 1)
			_, err = node.group.Checkpoint(ctx)
			require.ErrorIs(t, err, syscall.ENOSPC)
			if kill {
				for _, d := range disks {
					d.Kill()
				}
			}
			node.close()

			node = open()
			require.NoError(t, node.group.UnhealthyError())
			enqueue(10, 15)
			_, err = node.group.Checkpoint(ctx)
			require.NoError(t, err)
			require.NoError(t, node.group.ReclaimWAL())

			for _, d := range disks {
				d.Crash(sim.PowerLossDropAll)
			}
			node.close()

			node = open()
			defer node.close()
			clk.Advance(601 * time.Second)
			got := map[string]int{}
			for {
				claim, err := node.group.ClaimBatch(ctx, partID, ep, queueengine.ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   20,
					LeaseTTLMS: 20_000,
					ClientID:   "w",
				})
				require.NoError(t, err)
				if len(claim.Items) == 0 {
					break
				}
				for _, it := range claim.Items {
					got[string(it.Payload)]++
				}
			}
			require.Len(t, got, 15)
			for p, n := range got {
				require.Equal(t, 1, n, p)
			}
		})
	}
}

package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const MaxWALStripes = wal.MaxStripes

func (n *Node) walCoordinators() []*wal.NodeWALCoordinator {
	if len(n.walCoords) > 0 {
		return n.walCoords
	}
	if n.walCoord == nil {
		return nil
	}
	return []*wal.NodeWALCoordinator{n.walCoord}
}

// WALCoordinators returns the coordinators in manifest order.
func (n *Node) WALCoordinators() []*wal.NodeWALCoordinator {
	return slices.Clone(n.walCoordinators())
}

// WALCoordinatorForShard returns the same coordinator for every replica operation on this shard.
func (n *Node) WALCoordinatorForShard(id uint32) *wal.NodeWALCoordinator {
	if n.walLayout == nil {
		return n.walCoord
	}
	return n.walCoords[n.walLayout.Stripe(id)]
}

func (n *Node) stripeReplayBytes() int64 {
	keep := n.cfg.WALKeepReplayBytes
	if keep <= 0 || len(n.walCoords) < 2 {
		return keep
	}
	return 1 + (keep-1)/int64(len(n.walCoords))
}

func (n *Node) reclaimStripes(ctx context.Context, replicas []*mountedShard, fast bool) (int, error) {
	if len(n.walCoords) <= 1 {
		return n.reclaimStripe(ctx, n.walCoord, replicas, fast)
	}
	// segment numbers and checkpoint floors are local to one WAL.  a slow
	// sync on one stripe must not stop the others from deleting their files.
	type stripeWork struct {
		replicas []*mountedShard
		count    int
		err      error
	}
	work := make([]stripeWork, len(n.walCoords))
	for _, ms := range replicas {
		i := n.walLayout.Stripe(ms.shardID)
		work[i].replicas = append(work[i].replicas, ms)
	}
	healthy := 0
	for _, coord := range n.walCoords {
		if w := coord.WAL(); w != nil && !w.Halted() {
			healthy++
		}
	}
	var wg sync.WaitGroup
	for i, coord := range n.walCoords {
		if healthy > 0 {
			if w := coord.WAL(); w != nil && w.Halted() {
				continue
			}
		}
		wg.Go(func() {
			job := &work[i]
			job.count, job.err = n.reclaimStripe(ctx, coord, job.replicas, fast)
		})
	}
	wg.Wait()
	var count int
	var err error
	for i, job := range work {
		count += job.count
		if job.err != nil {
			err = errors.Join(err, fmt.Errorf("reclaim WAL stripe %d: %w", i, job.err))
		}
	}
	return count, err
}

// the run engine compares its budget with the bytes on its own stripe.
// the active segment and replay window cannot be reclaimed by a checkpoint.
func (n *Node) stripeCheckpointBudget() int64 {
	budget := n.walSoftWatermarkBytes()
	if budget <= 0 || len(n.walCoords) < 2 {
		return budget
	}
	share := max(1, budget/int64(len(n.walCoords)))
	if n.cfg.WALSoftWatermarkBytes > 0 {
		return share
	}
	seg := n.cfg.WALSegmentBytes
	if seg <= 0 {
		seg = wal.DefaultSegmentBytes
	}
	return max(share, satAddInt64(n.stripeReplayBytes(), satMulInt64(2, seg)))
}

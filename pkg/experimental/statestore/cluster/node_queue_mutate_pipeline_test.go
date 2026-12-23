package cluster

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// commitBarrierHook stops replication of each record until want records wait
// together.
type commitBarrierHook struct {
	next    engine.ReplicationHook
	arrived chan struct{}
	release chan struct{}
}

func (h *commitBarrierHook) OnMutation(ctx context.Context, rec wal.Record) error {
	h.arrived <- struct{}{}
	select {
	case <-h.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return h.next.OnMutation(ctx, rec)
}

// TestQueueGroupMutateItemByIDSharesCommits verifies that QueueGroup writes the
// records of many by-ID mutations before the first one commits, and that a
// follower gets the same result from the log.
func TestQueueGroupMutateItemByIDSharesCommits(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clk := newOffsetWallClock()
	pri, partIDs := openTestPipelinedQueueGroup(t, 4901, clk, queueengine.RolePrimary, false, 1)
	fol, _ := openTestPipelinedQueueGroup(t, 4902, clk, queueengine.RoleFollower, true, 1)
	pid, epoch := partIDs[0], partition.OwnershipEpoch(1)
	log := &delayedQueueRepHook{primary: pri, follower: fol}
	pri.SetReplicationHook(log)

	const items = 12
	scope := makeQueueV2Scope16(0xCA49, 1)
	ptr := makeQueuePointerForGroup(scope, 1, 1)
	keys := make([]stqueue.ItemKey, items)
	at := clk.NowMS() + 3_600_000
	for i := range items {
		id := fmt.Appendf(nil, "mut-%02d", i)
		keys[i] = stqueue.HashItemID(id)
		_, err := pri.Enqueue(ctx, pid, epoch, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  id,
			AtMS:    at + int64(i),
			Payload: []byte("body"),
		})
		require.NoError(t, err)
	}
	require.NoError(t, pri.FlushPendingReplicated())

	barrier := &commitBarrierHook{
		next:    log,
		arrived: make(chan struct{}, items),
		release: make(chan struct{}),
	}
	pri.SetReplicationHook(barrier)
	errs := make(chan error, items)
	for i := range items {
		go func() {
			errs <- pri.MutateItemByID(ctx, pid, epoch, stqueue.MutateItemByIDReq{
				ItemIDHash: keys[i],
				HasAtMS:    true,
				NewAtMS:    at + 60_000 + int64(i),
				Delete:     i%2 == 0,
			})
		}()
	}
	inFlight, timeout := 0, time.After(5*time.Second)
wait:
	for inFlight < items {
		select {
		case <-barrier.arrived:
			inFlight++
		case <-timeout:
			break wait
		}
	}
	close(barrier.release)
	for range items {
		require.NoError(t, <-errs)
	}
	require.Equal(t, items, inFlight, "by-ID mutations waited for each other")

	require.NoError(t, log.replayToFollower())
	for _, g := range []*QueueGroup{pri, fol} {
		part := g.partition(pid).qv2
		require.Equal(t, int64(items/2), part.Stats().ColdItems+part.Stats().HotItems)
	}
}

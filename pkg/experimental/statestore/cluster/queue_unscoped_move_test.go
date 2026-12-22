package cluster

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

type unscopedMoveFixture struct {
	tc     *queueV2TCPCluster
	ctx    context.Context
	health *ControllerPartitionHealth
	g1, g2 uint32
	part   PartitionRow
	ptr    stqueue.PointerKey
}

func newUnscopedMoveFixture(t *testing.T, partCount int) *unscopedMoveFixture {
	t.Helper()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 2,
		queuePartCount: partCount,
		rf:             3,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)
	tbl := tc.coord.Table()
	f := &unscopedMoveFixture{
		tc:     tc,
		ctx:    ctx,
		health: NewControllerPartitionHealth(tc.ctrl),
		g1:     tbl.QueueShardIDs[0],
		g2:     tbl.QueueShardIDs[1],
	}
	f.part = tbl.PartitionsForGroup(f.g1)[0]
	f.ptr = makeQueuePointerForGroup(findQueueScopeForPartition(t, tbl, f.part.PartitionID, 0x9911), 1, 1)
	queueTCPWaitUntil(t, 10*time.Second, "both groups healthy", func() bool {
		tn := tc.coord.Table()
		return f.health.IsGroupHealthyTarget(tn, f.g1) && f.health.IsGroupHealthyTarget(tn, f.g2)
	})
	return f
}

func (f *unscopedMoveFixture) run(i int) [16]byte {
	return makeQueueV2Scope16(0x5000, uint64(i+1))
}

func (f *unscopedMoveFixture) enqueue(t *testing.T, i int) stqueue.ItemKey {
	t.Helper()
	resp, err := f.tc.client.QueueEnqueue(f.ctx, stqueue.EnqueueReq{
		Pointer: f.ptr,
		ItemID:  fmt.Appendf(nil, "u-%d", i),
		GroupID: f.run(i),
		AtMS:    f.tc.clk.NowMS() + 600_000,
		Payload: []byte("p"),
	})
	require.NoError(t, err)
	return resp.ItemIDHash
}

func (f *unscopedMoveFixture) exists(t *testing.T, key stqueue.ItemKey) bool {
	t.Helper()
	_, err := f.tc.client.QueueGetItem(f.ctx, stqueue.GetItemReq{
		ItemIDHash: key,
		GroupScope: f.ptr.Scope.L4,
	})
	if err != nil {
		require.ErrorIs(t, err, stqueue.ErrNotFound)
		return false
	}
	return true
}

// TestQueueUnscopedCallsDuringPartitionMove steps a partition move and runs
// calls without a scope between the steps.  a call must either see the moving
// partition or return an error.
func TestQueueUnscopedCallsDuringPartitionMove(t *testing.T) {
	f := newUnscopedMoveFixture(t, 4)
	const jobs = 24
	keys := make([]stqueue.ItemKey, jobs)
	for i := range jobs {
		keys[i] = f.enqueue(t, i)
	}
	live, mutated := keys[jobs-1], keys[jobs-2]

	activeAnywhere := func() bool {
		tbl := f.tc.coord.Table()
		for _, g := range []uint32{f.g1, f.g2} {
			sr, _ := tbl.Shard(g)
			for _, pid := range f.tc.nodes[sr.Primary].QueueGroup(g).PrimaryPartitionIDs() {
				if pid == f.part.PartitionID {
					return true
				}
			}
		}
		return false
	}

	orch := NewPartitionMoveOrchestrator(f.tc.coord, NewTransportPartitionMoveClient(f.tc.coord.Table, f.tc.clientTr), f.health, PartitionMoveConfig{
		SnapChunkBytes: 32 << 10,
		TailFetchBytes: 64 << 10,
	})
	_, err := f.tc.coord.Propose(f.ctx, Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            f.part.PartitionID,
		ExpectedOwnershipEpoch: f.part.OwnershipEpoch,
		TargetGroupID:          f.g2,
	})
	require.NoError(t, err)

	const callTimeout = 400 * time.Millisecond
	acked := map[int]bool{}
	inactiveSteps, next, done := 0, 0, false
	for step := 0; step < 300 && !done; step++ {
		var serr error
		done, serr = orch.StepPartitionMove(f.ctx, uint64(step+1), f.tc.coord.Table(), f.part.PartitionID)
		if serr != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if done || activeAnywhere() || next >= jobs-2 {
			continue
		}
		inactiveSteps++
		call := func(fn func(ctx context.Context) error) error {
			cctx, cancel := context.WithTimeout(f.ctx, callTimeout)
			defer cancel()
			return fn(cctx)
		}
		if call(func(ctx context.Context) error {
			return f.tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{GroupID: f.run(next)})
		}) == nil {
			acked[next] = true
		}
		next++
		gerr := call(func(ctx context.Context) error {
			_, err := f.tc.client.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: live})
			return err
		})
		require.NotErrorIs(t, gerr, stqueue.ErrNotFound, "a live job in a moving partition was reported as missing")
		merr := call(func(ctx context.Context) error {
			return f.tc.client.QueueMutateItemByID(ctx, stqueue.MutateItemByIDReq{
				ItemIDHash: mutated,
				HasAtMS:    true,
				NewAtMS:    f.tc.clk.NowMS() + 700_000,
			})
		})
		require.NotErrorIs(t, merr, stqueue.ErrNotFound, "a live job in a moving partition was reported as missing")
		items, lerr := func() (stqueue.ItemsByGroupResp, error) {
			cctx, cancel := context.WithTimeout(f.ctx, callTimeout)
			defer cancel()
			return f.tc.client.QueueItemsByGroup(cctx, stqueue.ItemsByGroupReq{GroupID: f.run(jobs - 1)})
		}()
		if lerr == nil {
			require.Len(t, items.Items, 1, "a run with a job in a moving partition was reported as empty")
		}
	}
	require.True(t, done, "the move must complete")
	require.Positive(t, inactiveSteps, "the move must have a step in which no group serves the partition")
	for i := range next {
		if acked[i] {
			require.False(t, f.exists(t, keys[i]), "job %d survived an acked cancel", i)
			continue
		}
		// a caller repeats a failed cancel.
		require.NoError(t, f.tc.client.QueueCancelGroup(f.ctx, stqueue.CancelGroupReq{GroupID: f.run(i)}))
		require.NoError(t, f.tc.client.QueueCancelGroup(f.ctx, stqueue.CancelGroupReq{GroupID: f.run(i)}))
		require.False(t, f.exists(t, keys[i]))
	}
	require.True(t, f.exists(t, live), "a cancel of other runs must keep this job")
}

// TestQueueUnscopedCancelFollowsPartitionThatMovesDuringFanout moves the
// partition after its new group answered and before its old group answers.
func TestQueueUnscopedCancelFollowsPartitionThatMovesDuringFanout(t *testing.T) {
	f := newUnscopedMoveFixture(t, 4)
	key := f.enqueue(t, 0)

	var dstAnswered atomic.Bool
	srcSeen := make(chan struct{}, 64)
	release := make(chan struct{})
	f.tc.handlerMu.Lock()
	for _, nid := range f.tc.nodeOrder {
		orig := f.tc.handlers[nid]
		f.tc.handlers[nid] = func(hctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID != MsgQueueCancelGroup {
				return orig(hctx, msgID, payload)
			}
			req, err := DecodeQueueCancelGroupReq(payload)
			if err == nil && req.Header.ShardID == f.g1 {
				srcSeen <- struct{}{}
				<-release
			}
			id, b, herr := orig(hctx, msgID, payload)
			if err == nil && req.Header.ShardID == f.g2 {
				dstAnswered.Store(true)
			}
			return id, b, herr
		}
	}
	f.tc.handlerMu.Unlock()

	errCh := make(chan error, 1)
	go func() { errCh <- f.tc.client.QueueCancelGroup(f.ctx, stqueue.CancelGroupReq{GroupID: f.run(0)}) }()
	<-srcSeen
	queueTCPWaitUntil(t, 10*time.Second, "destination group answered", dstAnswered.Load)
	moveQueuePartitionOverTCP(t, f.ctx, f.tc, f.part.PartitionID, f.g2)
	close(release)

	require.NoError(t, <-errCh)
	require.False(t, f.exists(t, key), "the job survived an acked cancel")
}

// TestQueueUnscopedCallsWithDrainedGroup moves the only partition of a group
// away and checks that the empty group does not make calls fail.
func TestQueueUnscopedCallsWithDrainedGroup(t *testing.T) {
	f := newUnscopedMoveFixture(t, 2)
	key := f.enqueue(t, 0)
	moveQueuePartitionOverTCP(t, f.ctx, f.tc, f.part.PartitionID, f.g2)
	require.Empty(t, f.tc.coord.Table().PartitionsForGroup(f.g1))

	// the client table is still from before the move.
	ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
	defer cancel()
	_, err := f.tc.client.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: key})
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, f.tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{GroupID: f.run(0)}))
	}
	_, err = f.tc.client.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: key})
	require.ErrorIs(t, err, stqueue.ErrNotFound)
	_, err = f.tc.client.QueueListPointers(ctx, stqueue.ScopePath{}, 0)
	require.NoError(t, err)
}

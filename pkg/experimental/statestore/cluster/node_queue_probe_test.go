package cluster

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

func TestQueueRotateProbePool_CoalescingExclusivityAndBoundedConcurrency(t *testing.T) {
	t.Run("CoalescePendingMaxNowAndLookahead", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var wg sync.WaitGroup
		startBG := func(fn func()) bool {
			wg.Add(1)
			go func() {
				defer wg.Done()
				fn()
			}()
			return true
		}

		shard1Entered := make(chan struct{})
		releaseShard1 := make(chan struct{})
		shard2Done := make(chan queueRotateProbeReq, 4)

		// maxWorkers=1 so shard 2 stays pending while shard 1 is blocked.
		pool := newQueueRotateProbePool(ctx, 1, startBG, func(_ context.Context, req queueRotateProbeReq) {
			if req.shardID == 1 {
				close(shard1Entered)
				<-releaseShard1
				return
			}
			shard2Done <- req
		})
		defer func() {
			pool.Close()
			cancel()
			wg.Wait()
		}()

		pool.Trigger(1, 100, 10)
		<-shard1Entered

		// Trigger shard 2 repeatedly while queued; pool must coalesce to a single
		// execution carrying max(nowMS) and max(lookaheadMS).
		pool.Trigger(2, 100, 500)
		pool.Trigger(2, 250, 100)
		pool.Trigger(2, 200, 300)

		close(releaseShard1)

		select {
		case got := <-shard2Done:
			require.Equal(t, uint32(2), got.shardID)
			require.Equal(t, int64(250), got.nowMS)
			require.Equal(t, int64(500), got.lookaheadMS)
		case <-time.After(2 * time.Second):
			t.Fatal("shard 2 probe did not run")
		}

		// Ensure no duplicate execution for shard 2.
		select {
		case dup := <-shard2Done:
			t.Fatalf("unexpected duplicate execution for shard 2: %+v", dup)
		case <-time.After(25 * time.Millisecond):
		}
	})

	t.Run("PerShardExclusivityAndInFlightCoalescing", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var wg sync.WaitGroup
		startBG := func(fn func()) bool {
			wg.Add(1)
			go func() {
				defer wg.Done()
				fn()
			}()
			return true
		}

		var (
			activeOnShard1 atomic.Int32
			maxOnShard1    atomic.Int32
			callsOnShard1  atomic.Int32
			firstStarted   = make(chan struct{})
			releaseFirst   = make(chan struct{})
			secondResult   = make(chan queueRotateProbeReq, 4)
		)

		pool := newQueueRotateProbePool(ctx, 4, startBG, func(_ context.Context, req queueRotateProbeReq) {
			cur := activeOnShard1.Add(1)
			for {
				prev := maxOnShard1.Load()
				if cur <= prev || maxOnShard1.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer activeOnShard1.Add(-1)

			n := callsOnShard1.Add(1)
			if n == 1 {
				close(firstStarted)
				<-releaseFirst
				return
			}
			secondResult <- req
		})
		defer func() {
			pool.Close()
			cancel()
			wg.Wait()
		}()

		pool.Trigger(7, 100, 50)
		<-firstStarted

		// Fire 20 concurrent triggers for the same shard while the 1st probe is active.
		var trigWG sync.WaitGroup
		for i := 1; i <= 20; i++ {
			trigWG.Add(1)
			go func(v int64) {
				defer trigWG.Done()
				pool.Trigger(7, 100+v*10, 50+(21-v)*5)
			}(int64(i))
		}
		trigWG.Wait()

		// Release first probe: exactly 1 coalesced follow-up probe must run with
		// max(nowMS)=300 and max(lookaheadMS)=150.
		close(releaseFirst)

		select {
		case got := <-secondResult:
			require.Equal(t, uint32(7), got.shardID)
			require.Equal(t, int64(300), got.nowMS)
			require.Equal(t, int64(150), got.lookaheadMS)
		case <-time.After(2 * time.Second):
			t.Fatal("follow-up coalesced probe did not run")
		}

		select {
		case extra := <-secondResult:
			t.Fatalf("unexpected extra probe execution for shard 7: %+v", extra)
		case <-time.After(25 * time.Millisecond):
		}
		require.Equal(t, int32(1), maxOnShard1.Load(), "at most 1 probe may run concurrently per shard")
	})

	t.Run("BoundedConcurrencyAcrossManyShards", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var wg sync.WaitGroup
		startBG := func(fn func()) bool {
			wg.Add(1)
			go func() {
				defer wg.Done()
				fn()
			}()
			return true
		}

		const maxWorkers = 4
		const numShards = 12
		var (
			active    atomic.Int32
			maxActive atomic.Int32
			completed atomic.Int32
			reached4  = make(chan struct{})
			once4     sync.Once
			release   = make(chan struct{})
			allDone   = make(chan struct{})
		)

		pool := newQueueRotateProbePool(ctx, maxWorkers, startBG, func(_ context.Context, _ queueRotateProbeReq) {
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			if cur == maxWorkers {
				once4.Do(func() { close(reached4) })
			}
			<-release
			active.Add(-1)
			if completed.Add(1) == numShards {
				close(allDone)
			}
		})
		defer func() {
			pool.Close()
			cancel()
			wg.Wait()
		}()

		for sid := uint32(1); sid <= numShards; sid++ {
			pool.Trigger(sid, int64(sid*100), 50)
		}

		select {
		case <-reached4:
		case <-time.After(2 * time.Second):
			t.Fatalf("pool did not reach %d concurrent workers (maxActive=%d)", maxWorkers, maxActive.Load())
		}

		close(release)
		select {
		case <-allDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d/%d shards completed", completed.Load(), numShards)
		}
		require.Equal(t, int32(maxWorkers), maxActive.Load(),
			"active workers must be bounded at maxWorkers=%d", maxWorkers)
	})
}

func TestNode_AsyncRotateProbe_SimClockVsRealClock(t *testing.T) {
	t.Run("SimClockDisablesAsyncPoolByDefault", func(t *testing.T) {
		clk := sim.NewSimClock(time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC))
		h := newSingleNodeMultiShardQueueHarness(t, clk, 2, 64)
		require.Nil(t, h.node.queueRotateProbe.Load(),
			"SimClock nodes must leave async rotate probe pool disabled by default")
		require.Nil(t, h.node.triggerRotateProbeFn(h.shards[0]))
	})

	t.Run("RealClockEnablesLazyAsyncPool", func(t *testing.T) {
		h := newSingleNodeMultiShardQueueHarness(t, sys.NewRealClock(), 2, 64)
		pool := h.node.queueRotateProbe.Load()
		require.NotNil(t, pool, "RealClock nodes must initialize the async rotate probe pool")
		require.NotNil(t, h.node.triggerRotateProbeFn(h.shards[0]))
		pool.mu.Lock()
		workers := pool.workers
		pool.mu.Unlock()
		require.Equal(t, 0, workers, "pool must spawn zero idle workers before any rotating probe triggers")
	})
}

func TestNode_AsyncRotateProbe_ClaimWorkAndClaimWorkNode_FenceUnfenceCloseRace(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	const numShards = 4
	nodeID := "n-rot-race"
	addr := "n-rot-race:9000"
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: nodeID, Addr: addr, AZ: "az-a", BootID: "boot-rot-race"},
		},
		RF:             1,
		NumQueueShards: numShards,
	})
	require.NoError(t, err)

	n, err := NewNode(NodeConfig{
		NodeID:                                nodeID,
		Addr:                                  addr,
		BootID:                                "boot-rot-race",
		Clock:                                 clk,
		Coordinator:                           coord,
		Transport:                             mt.Client(addr),
		WALFS:                                 sim.NewSimFS(sim.NewRand(8801)),
		ShardFSFactory:                        makeQueueSimShardFSFactory(8800),
		KeyTTL:                                time.Hour,
		QueueUseMemCold:                       true,
		QueueUseMemColdIndex:                  true,
		QueueReadyHubMaxEntries:               4,
		QueueReadyHubMaxEntriesPerScope:       2,
		QueueReadyHubOverflowProbeInterval:    1,
		QueueReadyHubRotationDispatchInterval: 2,
		QueueLeaderInterval:                   50 * time.Millisecond,
		QueueMaintInterval:                    time.Hour,
		ClaimWorkLimit:                        256,
	})
	require.NoError(t, err)
	mt.Register(addr, n.HandleRPC)

	require.NoError(t, n.ReconcileTable(ctx, tbl))
	for _, sid := range tbl.QueueShardIDs {
		rep := n.Replica(sid)
		require.NotNil(t, rep)
		sent := rep.OnReportSent()
		rep.OnReportAck(sent, 5*time.Minute, clk.NowMS())
		require.True(t, rep.IsOpen())
	}
	waitCondReal(t, 5*time.Second, "all shards readyHub resynced", func() bool {
		for _, sid := range tbl.QueueShardIDs {
			qs := n.QueueShard(sid)
			if qs == nil || qs.ReadyHub().IsResyncing() {
				return false
			}
		}
		return true
	})

	cli, err := NewClient(ClientConfig{
		Transport:    mt.Client("rot-race-client"),
		Coordinator:  coord,
		Clock:        clk,
		MaxRetries:   3,
		RetryBackoff: 5 * time.Millisecond,
	})
	require.NoError(t, err)

	// Enqueue enough distinct due pointers across all shards so every shard's
	// bounded ReadyHub (MaxEntries=4) overflows and triggers async rotating probes.
	nowMS := clk.NowMS()
	for sIdx := 1; sIdx <= 40; sIdx++ {
		var l4 [16]byte
		l4[0] = byte(sIdx)
		l4[1] = 0xAA
		ptr := stqueue.PointerKey{
			Scope:    stqueue.ScopePath{L1: [16]byte{1}, L2: [16]byte{2}, L3: [16]byte{3}, L4: l4},
			BucketID: 1,
			KeyHash:  uint64(sIdx),
		}
		for item := 1; item <= 3; item++ {
			_, enqErr := cli.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("rot-race-s%d-i%d", sIdx, item)),
				AtMS:    nowMS - 1000 + int64(sIdx*10+item),
			})
			require.NoError(t, enqErr)
		}
	}

	// Verify both ClaimWork (single-shard RPC) and ClaimWorkNode (multi-shard RPC)
	// trigger async rotating probes cleanly while concurrently fencing, unfencing,
	// and eventually closing the node under -race.
	runCtx, cancelRun := context.WithCancel(ctx)
	var workersWG sync.WaitGroup

	// 4 goroutines calling QueueClaimWork directly on individual shards.
	for i, sid := range tbl.QueueShardIDs {
		workersWG.Add(1)
		go func(idx int, shardID uint32) {
			defer workersWG.Done()
			var owner [16]byte
			owner[0] = byte(idx + 1)
			for step := 0; step < 15 && runCtx.Err() == nil; step++ {
				resp, cErr := cli.QueueClaimWork(runCtx, shardID, stqueue.ClaimWorkReq{
					OwnerID:    owner,
					ClientID:   fmt.Sprintf("cw-%d", idx),
					MaxItems:   1,
					LeaseTTLMS: 5000,
					MaxWait:    5 * time.Millisecond,
				})
				if cErr == nil && len(resp.Items) > 0 {
					_ = cli.QueueAckLease(runCtx, stqueue.AckLeaseReq{
						ItemIDHash: resp.Items[0].ItemIDHash,
						LeaseToken: resp.Items[0].LeaseToken,
					})
				}
			}
		}(i, sid)
	}

	// 4 goroutines calling QueueClaimWorkNode across all shards on the node.
	for i := 0; i < 4; i++ {
		workersWG.Add(1)
		go func(idx int) {
			defer workersWG.Done()
			var owner [16]byte
			owner[0] = byte(idx + 20)
			for step := 0; step < 15 && runCtx.Err() == nil; step++ {
				resp, cErr := cli.QueueClaimWorkNode(runCtx, addr, stqueue.ClaimWorkNodeReq{
					OwnerID:    owner,
					ClientID:   fmt.Sprintf("cwn-%d", idx),
					MaxItems:   1,
					LeaseTTLMS: 5000,
					MaxWait:    5 * time.Millisecond,
				})
				if cErr == nil && len(resp.Resp.Items) > 0 {
					_ = cli.QueueAckLease(runCtx, stqueue.AckLeaseReq{
						ItemIDHash: resp.Resp.Items[0].ItemIDHash,
						LeaseToken: resp.Resp.Items[0].LeaseToken,
					})
				}
			}
		}(i)
	}

	// Concurrently fence and unfence shard 0 while ClaimWork / ClaimWorkNode and
	// async rotate probes are running!
	targetShard := tbl.QueueShardIDs[0]
	qs := n.QueueShard(targetShard)
	require.NotNil(t, qs)
	for cycle := 0; cycle < 3; cycle++ {
		time.Sleep(5 * time.Millisecond)
		term, _, _, fErr := qs.Fence()
		if fErr == nil {
			time.Sleep(2 * time.Millisecond)
			qs.Unfence(term + 1)
		}
	}

	// Wait for worker traffic to finish or close the node cleanly while probes may still be active.
	workersWG.Wait()
	cancelRun()

	// Verify invariants on every shard before closing.
	for _, sid := range tbl.QueueShardIDs {
		if shard := n.QueueShard(sid); shard != nil && shard.ReadyHub() != nil {
			require.NoError(t, shard.ReadyHub().VerifyInvariants())
		}
	}

	// Close the node and verify all background rotate-probe workers drain cleanly.
	require.NoError(t, n.Close())
	pool := n.queueRotateProbe.Load()
	require.NotNil(t, pool)
	pool.mu.Lock()
	remainingWorkers := pool.workers
	pool.mu.Unlock()
	require.Equal(t, 0, remainingWorkers, "all rotate-probe workers must exit before Node.Close returns")
}

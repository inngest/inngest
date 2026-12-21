package cluster

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func recordPeakInt32(peak *atomic.Int32, cur int32) {
	for {
		prev := peak.Load()
		if cur <= prev || peak.CompareAndSwap(prev, cur) {
			return
		}
	}
}

func TestParallelShardMounting(t *testing.T) {
	t.Run("parallel mount of 12 mixed shards is concurrent, bounded, and deterministic", func(t *testing.T) {
		ctx := context.Background()
		clk := sys.NewRealClock()
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := NewMemTransport(clk)

		const (
			numRun       = 8
			numIdem      = 4
			totalShards  = numRun + numIdem
			perMountWait = 40 * time.Millisecond
			workers      = 4
		)

		_, err := coord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{{
				ID:     "n1",
				Addr:   "n1:9000",
				AZ:     "az-a",
				BootID: "n1-boot-1",
				Voter:  true,
			}},
			RF:            1,
			NumRunShards:  numRun,
			NumIdemShards: numIdem,
			LeaseTTLMS:    (10 * time.Second).Milliseconds(),
		})
		require.NoError(t, err)

		var inFlight atomic.Int32
		var peakInFlight atomic.Int32
		var fsCalls atomic.Int32
		innerFS := makeKVSimShardFSFactory(42000)

		start := time.Now()
		node, err := NewNode(NodeConfig{
			NodeID:           "n1",
			Addr:             "n1:9000",
			AZ:               "az-a",
			BootID:           "n1-boot-1",
			Voter:            true,
			RF:               1,
			WALFS:            sim.NewSimFS(sim.NewRand(42001)),
			Clock:            clk,
			Coordinator:      coord,
			Transport:        mt.Client("n1:9000"),
			KeyTTL:           time.Hour,
			RunMaxRuns:       256,
			RunIndexSprigs:   1,
			RunArenaBytes:    4 << 20,
			RunMaintInterval: -1,
			MountConcurrency: workers,
			ShardFSFactory: func(shardID uint32, kind ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
				fsCalls.Add(1)
				cur := inFlight.Add(1)
				recordPeakInt32(&peakInFlight, cur)
				time.Sleep(perMountWait)
				inFlight.Add(-1)
				return innerFS(shardID, kind)
			},
		})
		elapsed := time.Since(start)
		require.NoError(t, err)
		defer func() { require.NoError(t, node.Close()) }()

		require.Equal(t, int32(totalShards), fsCalls.Load())
		require.Greater(t, peakInFlight.Load(), int32(1), "expected concurrent shard mounts with MountConcurrency=%d", workers)
		require.LessOrEqual(t, peakInFlight.Load(), int32(workers), "in-flight shard mounts must stay bounded by MountConcurrency")

		seqSum := time.Duration(totalShards) * perMountWait
		require.Less(t, elapsed, seqSum-perMountWait*2,
			"parallel mount elapsed (%v) should be substantially faster than sequential sum (%v)", elapsed, seqSum)

		tbl := coord.Table()
		require.Len(t, tbl.Shards, totalShards)
		node.mu.RLock()
		require.Len(t, node.replicas, totalShards)
		node.mu.RUnlock()

		for _, sr := range tbl.Shards {
			rep := node.Replica(sr.ShardID)
			require.NotNil(t, rep, "shard %d missing after parallel mount", sr.ShardID)
			require.Equal(t, sr.Kind, rep.Kind())
			switch sr.Kind {
			case ShardKindRun:
				require.NotNil(t, node.Engine(sr.ShardID))
			case ShardKindIdem:
				require.NotNil(t, node.IdemStore(sr.ShardID))
			}
		}
	})

	t.Run("closing node mid-parallel-mount cleans up all opened shards and budget", func(t *testing.T) {
		ctx := context.Background()
		clk := sys.NewRealClock()
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := NewMemTransport(clk)

		perShardEst, err := engine.EstimateInitialRunIndexBytes(256, 0, 1)
		require.NoError(t, err)
		budgetBytes := perShardEst * 16

		innerFS := makeKVSimShardFSFactory(43000)
		allEntered := make(chan struct{})
		release := make(chan struct{})
		var enteredCount atomic.Int32
		var closeOnce sync.Once

		node, err := NewNode(NodeConfig{
			NodeID:              "n1",
			Addr:                "n1:9000",
			AZ:                  "az-a",
			BootID:              "n1-boot-1",
			Voter:               true,
			RF:                  1,
			WALFS:               sim.NewSimFS(sim.NewRand(43001)),
			Clock:               clk,
			Coordinator:         coord,
			Transport:           mt.Client("n1:9000"),
			KeyTTL:              time.Hour,
			RunMaxRuns:          256,
			RunIndexSprigs:      1,
			RunArenaBytes:       4 << 20,
			RunMaintInterval:    -1,
			RunIndexBudgetBytes: budgetBytes,
			MountConcurrency:    4,
			ShardFSFactory: func(shardID uint32, kind ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
				if enteredCount.Add(1) >= 4 {
					closeOnce.Do(func() { close(allEntered) })
				}
				<-release
				return innerFS(shardID, kind)
			},
		})
		require.NoError(t, err)

		tbl, err := coord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{{
				ID:     "n1",
				Addr:   "n1:9000",
				AZ:     "az-a",
				BootID: "n1-boot-1",
				Voter:  true,
			}},
			RF:            1,
			NumRunShards:  8,
			NumIdemShards: 4,
			LeaseTTLMS:    (10 * time.Second).Milliseconds(),
		})
		require.NoError(t, err)

		reconcileErrCh := make(chan error, 1)
		go func() {
			reconcileErrCh <- node.ReconcileTable(ctx, tbl)
		}()

		select {
		case <-allEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for 4 parallel mount workers to enter ShardFSFactory")
		}

		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- node.Close()
		}()

		// Close must wait for ReconcileTable (owning reconcileMu) to finish.
		select {
		case err := <-closeErrCh:
			close(release)
			<-reconcileErrCh
			t.Fatalf("Node.Close returned before ReconcileTable finished mid-mount: %v", err)
		case <-time.After(100 * time.Millisecond):
		}

		close(release)

		select {
		case recErr := <-reconcileErrCh:
			require.ErrorIs(t, recErr, ErrReplicaClosed)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for ReconcileTable after release")
		}

		select {
		case closeErr := <-closeErrCh:
			require.NoError(t, closeErr)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Node.Close")
		}

		node.mu.RLock()
		require.Empty(t, node.replicas, "no shards may remain mounted after Close")
		node.mu.RUnlock()
		require.Zero(t, node.RunIndexBudget().UsedBytes(), "all RunIndex budget bytes must be released after mid-mount Close")
	})

	t.Run("exact RunIndex budget enforcement under concurrent mounts", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := NewMemTransport(clk)

		perShardEst, err := engine.EstimateInitialRunIndexBytes(256, 0, 1)
		require.NoError(t, err)
		// Budget fits EXACTLY 3 Run shards (out of 8 assigned Run shards).
		const allowedRunShards = 3
		budgetBytes := perShardEst * allowedRunShards

		var (
			fsMu        sync.Mutex
			openedRunID []uint32
		)
		innerFS := makeKVSimShardFSFactory(44000)

		node, err := NewNode(NodeConfig{
			NodeID:              "n1",
			Addr:                "n1:9000",
			AZ:                  "az-a",
			BootID:              "n1-boot-1",
			Voter:               true,
			RF:                  1,
			WALFS:               sim.NewSimFS(sim.NewRand(44001)),
			Clock:               clk,
			Coordinator:         coord,
			Transport:           mt.Client("n1:9000"),
			KeyTTL:              time.Hour,
			RunMaxRuns:          256,
			RunIndexSprigs:      1,
			RunArenaBytes:       4 << 20,
			RunMaintInterval:    -1,
			RunIndexBudgetBytes: budgetBytes,
			MountConcurrency:    4,
			ShardFSFactory: func(shardID uint32, kind ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
				if kind == ShardKindRun {
					fsMu.Lock()
					openedRunID = append(openedRunID, shardID)
					fsMu.Unlock()
				}
				return innerFS(shardID, kind)
			},
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, node.Close()) }()

		tbl, err := coord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{{
				ID:     "n1",
				Addr:   "n1:9000",
				AZ:     "az-a",
				BootID: "n1-boot-1",
				Voter:  true,
			}},
			RF:            1,
			NumRunShards:  8,
			NumIdemShards: 2,
			LeaseTTLMS:    (10 * time.Second).Milliseconds(),
		})
		require.NoError(t, err)

		recErr := node.ReconcileTable(ctx, tbl)
		require.ErrorIs(t, recErr, statestore.ErrInvalidArg)

		// Exactly the first 3 Run shards in deterministic ShardID order must be
		// opened and mounted; the 5 over-budget Run shards must never touch disk.
		require.Equal(t, allowedRunShards, node.mountedRunCount())
		fsMu.Lock()
		require.Len(t, openedRunID, allowedRunShards, "over-budget Run shards must be rejected before openShardFS")
		fsMu.Unlock()

		for i, sid := range tbl.RunShardIDs {
			if i < allowedRunShards {
				require.NotNil(t, node.Engine(sid), "in-budget Run shard %d should be mounted", sid)
			} else {
				require.Nil(t, node.Engine(sid), "over-budget Run shard %d must not be mounted", sid)
			}
		}
		// All Idem shards are unaffected by RunIndexBudgetBytes and must mount.
		for _, sid := range tbl.IdemShardIDs {
			require.NotNil(t, node.IdemStore(sid), "Idem shard %d should be mounted", sid)
		}
		require.LessOrEqual(t, node.RunIndexBudget().UsedBytes(), budgetBytes)
	})

	t.Run("negative concurrency config rejected", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		_, err := NewNode(NodeConfig{
			NodeID:           "n1",
			InMemory:         true,
			Clock:            clk,
			KeyTTL:           time.Hour,
			MountConcurrency: -1,
		})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)

		_, err = NewNode(NodeConfig{
			NodeID:                "n1",
			InMemory:              true,
			Clock:                 clk,
			KeyTTL:                time.Hour,
			MaxConcurrentCatchups: -1,
		})
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
	})
}

func TestCatchupConcurrencySemaphore(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := NewMemTransport(clk)

	const (
		numRunShards = 8
		maxCatchups  = 2
	)

	_, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-boot-1", Voter: true},
		},
		RF:             1,
		NumRunShards:   numRunShards,
		NumIdemShards:  1,
		NumKVShards:    1,
		NumQueueShards: 1,
		LeaseTTLMS:     (30 * time.Second).Milliseconds(),
	})
	require.NoError(t, err)

	n1, err := NewNode(NodeConfig{
		NodeID:           "n1",
		Addr:             "n1:9000",
		AZ:               "az-a",
		BootID:           "n1-boot-1",
		Voter:            true,
		RF:               1,
		WALFS:            sim.NewSimFS(sim.NewRand(51001)),
		ShardFSFactory:   makeQueueSimShardFSFactory(51100),
		Clock:            clk,
		Coordinator:      coord,
		Transport:        mt.Client("n1:9000"),
		KeyTTL:           time.Hour,
		RunMaxRuns:       256,
		RunIndexSprigs:   1,
		RunArenaBytes:    4 << 20,
		RunMaintInterval: -1,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, n1.Close()) }()

	var (
		activeCatchups atomic.Int32
		peakCatchups   atomic.Int32
		totalStarted   atomic.Int32
		chunkDelay     atomic.Int64 // nanoseconds
		blockStartMu   sync.Mutex
		blockStartCh   chan struct{}
		startEntered   chan uint32
	)
	mt.Register("n1:9000", func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		switch msgID {
		case MsgCatchupStartReq:
			req, decErr := DecodeCatchupStartReq(payload)
			if decErr == nil {
				cur := activeCatchups.Add(1)
				recordPeakInt32(&peakCatchups, cur)
				totalStarted.Add(1)
				blockStartMu.Lock()
				enterCh := startEntered
				waitCh := blockStartCh
				blockStartMu.Unlock()
				if enterCh != nil {
					select {
					case enterCh <- req.ShardID:
					default:
					}
				}
				if waitCh != nil && n1.Replica(req.ShardID).Kind() == ShardKindRun {
					select {
					case <-waitCh:
					case <-rpcCtx.Done():
						activeCatchups.Add(-1)
						return 0, nil, rpcCtx.Err()
					}
				}
			}
			respID, respBytes, callErr := n1.HandleRPC(rpcCtx, msgID, payload)
			if callErr != nil {
				activeCatchups.Add(-1)
			} else if respID == MsgCatchupStartResp {
				if resp, rErr := DecodeCatchupStartResp(respBytes); rErr != nil || !resp.OK {
					activeCatchups.Add(-1)
				}
			}
			return respID, respBytes, callErr
		case MsgCatchupBlockChunkReq:
			if d := time.Duration(chunkDelay.Load()); d > 0 {
				time.Sleep(d)
			}
			return n1.HandleRPC(rpcCtx, msgID, payload)
		case MsgCatchupDoneReq:
			respID, respBytes, callErr := n1.HandleRPC(rpcCtx, msgID, payload)
			activeCatchups.Add(-1)
			return respID, respBytes, callErr
		default:
			return n1.HandleRPC(rpcCtx, msgID, payload)
		}
	})

	require.NoError(t, n1.Start(ctx))
	tbl := coord.Table()
	for _, sr := range tbl.Shards {
		rep := n1.Replica(sr.ShardID)
		require.NotNil(t, rep)
		deadline := time.Now().Add(5 * time.Second)
		for !rep.IsOpen() && time.Now().Before(deadline) {
			_, _ = n1.SendReport(ctx)
			time.Sleep(5 * time.Millisecond)
		}
		require.True(t, rep.IsOpen(), "primary shard %d did not open", sr.ShardID)
	}

	// Seed every Run shard on n1 and flush to cold storage so full snapshot
	// catchup transfers real cold blocks for all 8 shards.
	client, err := NewClient(ClientConfig{
		Transport:   mt.Client("client:1"),
		Coordinator: coord,
		Clock:       clk,
	})
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	seededRuns := make(map[uint32]ulid.ULID, numRunShards)
	var seq uint64
	for _, sid := range tbl.RunShardIDs {
		var runID ulid.ULID
		nowMS := uint64(clk.NowMS())
		for {
			seq++
			runID = ulid.ULID{}
			runID[0] = byte(nowMS >> 40)
			runID[1] = byte(nowMS >> 32)
			runID[2] = byte(nowMS >> 24)
			runID[3] = byte(nowMS >> 16)
			runID[4] = byte(nowMS >> 8)
			runID[5] = byte(nowMS)
			runID[6] = byte(seq >> 56)
			runID[14] = byte(sid)
			runID[15] = byte(seq)
			if sr, _, ok := tbl.RouteRun(runID); ok && sr.ShardID == sid {
				break
			}
		}
		_, err := client.CreateRecord(ctx, record.CreateRecordReq{
			ID:   runID,
			Meta: record.RecordMeta{ID: runID, Body: []byte(fmt.Sprintf(`{"shard":%d}`, sid))},
		})
		require.NoError(t, err)
		require.NoError(t, n1.Engine(sid).FlushRun(runID))
		seededRuns[sid] = runID
	}

	_, err = coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-boot-1", Voter: true},
	})
	require.NoError(t, err)

	for sid, row := range tbl.Shards {
		_, err = coord.Propose(ctx, Command{
			Type:          CmdAddReplica,
			ShardID:       sid,
			ExpectedEpoch: row.Epoch,
			NodeID:        "n2",
		})
		require.NoError(t, err)
	}
	tbl = coord.Table()
	require.NoError(t, n1.ReconcileTable(ctx, tbl))

	// Create follower n2 WITHOUT starting background loops yet so we control
	// simultaneous RunFullCatchup invocations deterministically.
	n2, err := NewNode(NodeConfig{
		NodeID:                "n2",
		Addr:                  "n2:9000",
		AZ:                    "az-b",
		BootID:                "n2-boot-1",
		Voter:                 true,
		RF:                    2,
		WALFS:                 sim.NewSimFS(sim.NewRand(52001)),
		ShardFSFactory:        makeQueueSimShardFSFactory(52100),
		Clock:                 clk,
		Transport:             mt.Client("n2:9000"),
		KeyTTL:                time.Hour,
		RunMaxRuns:            256,
		RunIndexSprigs:        1,
		RunArenaBytes:         4 << 20,
		RunMaintInterval:      -1,
		MaxConcurrentCatchups: maxCatchups,

		CatchupBandwidthBytesPerSec: 96 << 20,
		CatchupFlushBytesPerSec:     48 << 20,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, n2.Close()) }()
	mt.Register("n2:9000", n2.HandleRPC)

	assigned := tbl.ShardsForNode("n2")
	require.Len(t, assigned, numRunShards+3)
	mounted, mountErrs, closed := n2.mountShardsParallel(assigned)
	require.False(t, closed)
	require.Empty(t, mountErrs)
	require.Len(t, mounted, len(assigned))
	require.Equal(t, int64(96<<20), n2.catchupLimiter.Rate())
	for _, sr := range assigned {
		rep := mounted[sr.ShardID].replica
		require.Same(t, n2.catchupLimiter, rep.cfg.CatchupLimiter)
		require.Equal(t, int64(48<<20), rep.cfg.CatchupFlushBytesPerSec)
		require.NoError(t, rep.ApplyTable(ctx, tbl))
	}

	// simultaneous full-snapshot catchup across all 8 shards with
	// MaxConcurrentCatchups=2.
	chunkDelay.Store(int64(35 * time.Millisecond))
	var wg sync.WaitGroup
	errs := make([]error, numRunShards)
	for i, sid := range tbl.RunShardIDs {
		ms := mounted[sid]
		wg.Add(1)
		go func(idx int, m *mountedShard) {
			defer wg.Done()
			errs[idx] = m.replica.RunFullCatchup(ctx, "n1:9000", m.catchupFS)
		}(i, ms)
	}
	wg.Wait()
	chunkDelay.Store(0)

	for i, cErr := range errs {
		require.NoError(t, cErr, "shard %d catchup failed", tbl.RunShardIDs[i])
	}
	require.Equal(t, int32(numRunShards), totalStarted.Load())
	require.LessOrEqual(t, peakCatchups.Load(), int32(maxCatchups),
		"peak simultaneous catchups (%d) exceeded MaxConcurrentCatchups (%d)", peakCatchups.Load(), maxCatchups)
	require.Equal(t, int32(maxCatchups), peakCatchups.Load(),
		"expected catchup concurrency to saturate MaxConcurrentCatchups=%d", maxCatchups)
	require.Empty(t, n2.runCatchupSem, "all semaphore slots must be released after catchups finish")

	// Verify all 8 shards received their seeded runs.
	for sid, runID := range seededRuns {
		exists, getErr := n2.Engine(sid).RecordExists(ctx, runID)
		require.NoError(t, getErr, "RecordExists failed on follower shard %d", sid)
		require.True(t, exists, "missing seeded run on follower shard %d", sid)
	}

	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	entered := make(chan uint32, numRunShards)
	blockStartMu.Lock()
	blockStartCh = gate
	startEntered = entered
	blockStartMu.Unlock()

	holdErrs := make(chan error, maxCatchups)
	for i := range maxCatchups {
		ms := mounted[tbl.RunShardIDs[i]]
		go func(m *mountedShard) {
			holdErrs <- m.replica.RunFullCatchup(ctx, "n1:9000", m.catchupFS)
		}(ms)
	}
	// Wait until both semaphore slots are occupied inside MsgCatchupStartReq.
	for range maxCatchups {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for catchup slots to fill")
		}
	}
	require.Equal(t, maxCatchups, len(n2.runCatchupSem))

	// a run snapshot can take minutes.  the other shards must rejoin
	// InSync while every run slot is still in use.
	otherIDs := []uint32{tbl.IdemShardIDs[0], tbl.KVShardIDs[0], tbl.QueueShardIDs[0]}
	require.Equal(t, maxCatchups, cap(n2.nonRunCatchupSem))
	otherCtx, cancelOther := context.WithTimeout(ctx, 5*time.Second)
	defer cancelOther()
	for _, sid := range otherIDs {
		ms := mounted[sid]
		require.Equal(t, n2.nonRunCatchupSem, ms.replica.cfg.CatchupSem)
		require.NoError(t, ms.replica.RunCatchup(otherCtx, "n1:9000", ms.catchupFS), "shard %d", sid)
	}
	require.Empty(t, n2.nonRunCatchupSem)
	require.Eventually(t, func() bool {
		current := coord.Table()
		for _, sid := range otherIDs {
			if !slices.Contains(current.Shards[sid].InSync, "n2") {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, maxCatchups, len(n2.runCatchupSem))

	// a queued run catchup must still honor cancellation.
	queuedCtx, cancelQueued := context.WithCancel(ctx)
	queuedDone := make(chan error, 1)
	go func() {
		ms := mounted[tbl.RunShardIDs[maxCatchups]]
		queuedDone <- ms.replica.RunFullCatchup(queuedCtx, "n1:9000", ms.catchupFS)
	}()
	time.Sleep(40 * time.Millisecond)
	cancelQueued()

	select {
	case qErr := <-queuedDone:
		require.ErrorIs(t, qErr, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("queued catchup did not exit promptly after context cancellation")
	}

	// Release the 2 held catchups and ensure all slots return cleanly.
	release()
	blockStartMu.Lock()
	blockStartCh = nil
	startEntered = nil
	blockStartMu.Unlock()

	for range maxCatchups {
		select {
		case hErr := <-holdErrs:
			require.NoError(t, hErr)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for held catchup to finish")
		}
	}
	require.Empty(t, n2.runCatchupSem, "semaphore slots must be completely free after cancellation + completion")

	// Confirm another catchup acquires and completes cleanly (no leaked slot).
	msCheck := mounted[tbl.RunShardIDs[maxCatchups+1]]
	require.NoError(t, msCheck.replica.RunFullCatchup(ctx, "n1:9000", msCheck.catchupFS))
	require.Empty(t, n2.runCatchupSem)
}

type slowResetKVGroup struct {
	*KVGroup
	delay        time.Duration
	inReset      atomic.Bool
	resetEntered chan struct{}
	enterOnce    sync.Once
}

func (s *slowResetKVGroup) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	s.inReset.Store(true)
	defer s.inReset.Store(false)
	s.enterOnce.Do(func() {
		if s.resetEntered != nil {
			close(s.resetEntered)
		}
	})
	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	return s.KVGroup.ResetFromSnapshot(term, snapLSN, prefixHash)
}

func TestResetFromSnapshotKeepalive(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := NewMemTransport(clk)

	const (
		shardID      uint32 = 1
		stallTimeout        = 100 * time.Millisecond // primary replayTimeout = 4*100ms = 400ms
		resetDelay          = 550 * time.Millisecond // 5.5x CatchupStallTimeout (> replayTimeout!)
	)

	var (
		keepalivesTotal       atomic.Int32
		keepalivesDuringReset atomic.Int32
		resetGroup            *slowResetKVGroup
	)

	openKVNode := func(
		nodeID, addr string,
		wrapStore func(*KVGroup) shardStore,
		intercept func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error),
	) (*KVGroup, *Replica) {
		t.Helper()
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(61000+uint64(nodeID[1]))), wal.WithPerShardLSN(true), wal.WithClock(clk))
		require.NoError(t, err)
		wCoord := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = wCoord.Close() })

		memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		t.Cleanup(func() { _ = memPool.Close() })

		sh, err := OpenKVGroup(KVGroupConfig{
			GroupID:        shardID,
			Clock:          clk,
			WALCoord:       wCoord,
			WAL:            w,
			MemDB:          memPool.DBForGroup(shardID),
			CommitTracking: true,
			StartFenced:    true,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sh.Close() })

		var store shardStore = sh
		if wrapStore != nil {
			store = wrapStore(sh)
		}

		rep, err := NewReplica(ReplicaConfig{
			ShardID:             shardID,
			Kind:                ShardKindKV,
			NodeID:              nodeID,
			BootID:              nodeID + "-boot",
			SelfAddr:            addr,
			Clock:               clk,
			WALCoord:            wCoord,
			Coordinator:         coord,
			Transport:           mt,
			Store:               store,
			TailMaxBytes:        16 << 20,
			TailMaxRecords:      2048,
			CatchupLiveBufSize:  1024,
			CatchupStallTimeout: stallTimeout,
			ResolveAddr: func(id string) string {
				return id + ":9000"
			},
		})
		require.NoError(t, err)
		t.Cleanup(rep.Stop)

		mt.Register(addr, func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if intercept != nil {
				return intercept(msgID, payload, func() (uint8, []byte, error) {
					return rep.HandleRPC(rpcCtx, msgID, payload)
				})
			}
			return rep.HandleRPC(rpcCtx, msgID, payload)
		})
		return sh, rep
	}

	n1Shard, n1Rep := openKVNode("n1", "n1:9000", nil,
		func(msgID uint8, payload []byte, next func() (uint8, []byte, error)) (uint8, []byte, error) {
			if msgID == MsgCatchupBlockChunkReq {
				if req, decErr := DecodeCatchupChunkReq(payload); decErr == nil && req.Filename == "" && req.Length == 0 {
					keepalivesTotal.Add(1)
					if resetGroup != nil && resetGroup.inReset.Load() {
						keepalivesDuringReset.Add(1)
					}
				}
			}
			return next()
		},
	)
	n2Shard, n2Rep := openKVNode("n2", "n2:9000", func(g *KVGroup) shardStore {
		resetGroup = &slowResetKVGroup{
			KVGroup:      g,
			delay:        resetDelay,
			resetEntered: make(chan struct{}),
		}
		return resetGroup
	}, nil)

	_, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-boot", Voter: true},
		},
		RF:          1,
		NumKVShards: 1,
	})
	require.NoError(t, err)
	tbl, err := coord.Propose(ctx, Command{
		Type: CmdRegisterNode,
		Node: NodeRow{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "n2-boot", Voter: true},
	})
	require.NoError(t, err)

	require.NoError(t, n1Rep.ApplyTable(ctx, tbl))
	grantKVTestLease(n1Rep, clk, 60*time.Second)

	setOnPrimary := func(k kvstore.Key, val []byte) {
		t.Helper()
		_, setErr := n1Shard.Table().Set(ctx, kvstore.SetReq{Key: k, Value: val})
		require.NoError(t, setErr)
	}

	// Seed snapshot keys on primary n1.
	initialKeys := make(map[string][]byte, 4)
	for i := range 4 {
		name := fmt.Sprintf("snap-%d", i)
		val := makeDeterministicVal(64<<10, byte(i+1))
		initialKeys[name] = val
		setOnPrimary(makeKVTestKey("ka", name), val)
	}
	require.NoError(t, n1Shard.FlushPendingReplicated())

	// Add follower n2.
	curRow, _ := coord.Table().Shard(shardID)
	tbl, err = coord.Propose(ctx, Command{
		Type:          CmdAddReplica,
		ShardID:       shardID,
		ExpectedEpoch: curRow.Epoch,
		NodeID:        "n2",
	})
	require.NoError(t, err)
	require.NoError(t, n1Rep.ApplyTable(ctx, tbl))
	require.NoError(t, n2Rep.ApplyTable(ctx, tbl))

	catchupFS := sim.NewSimFS(sim.NewRand(62001))
	catchupErrCh := make(chan error, 1)
	go func() {
		catchupErrCh <- n2Rep.RunFullCatchup(ctx, "n1:9000", catchupFS)
	}()

	// Wait until follower enters ResetFromSnapshot, then write live mutations
	// on primary n1 so replay tail replay is also exercised!
	select {
	case <-resetGroup.resetEntered:
	case err := <-catchupErrCh:
		t.Fatalf("catchup exited before entering ResetFromSnapshot: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for ResetFromSnapshot to start")
	}

	liveKeys := make(map[string][]byte, 6)
	for i := range 6 {
		name := fmt.Sprintf("live-%d", i)
		val := makeDeterministicVal(4<<10, byte(i+40))
		liveKeys[name] = val
		setOnPrimary(makeKVTestKey("ka", name), val)
	}

	select {
	case err := <-catchupErrCh:
		require.NoError(t, err, "ResetFromSnapshot exceeding 4*CatchupStallTimeout must stay alive via install keepalives (zero ErrCatchupStalled)")
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for RunFullCatchup to complete")
	}

	require.GreaterOrEqual(t, keepalivesDuringReset.Load(), int32(3),
		"expected periodic keepalives during ResetFromSnapshot (got %d during reset, %d total)",
		keepalivesDuringReset.Load(), keepalivesTotal.Load())
	require.Zero(t, n1Rep.ActiveCatchupSessions(), "primary must cleanly close and unpin catchup session after CatchupDone")

	// verify both snapshot keys and replay tail-replayed live keys on follower.
	n2Shard.SetCommittedLSN(n1Shard.CommittedLSN())
	require.NoError(t, n2Shard.FlushPendingReplicated())
	for name, want := range initialKeys {
		_, got, getErr := n2Shard.Table().Get(ctx, makeKVTestKey("ka", name), nil)
		require.NoError(t, getErr, "missing snapshot key %s on follower", name)
		require.True(t, bytes.Equal(want, got), "snapshot key %s mismatch", name)
	}
	for name, want := range liveKeys {
		_, got, getErr := n2Shard.Table().Get(ctx, makeKVTestKey("ka", name), nil)
		require.NoError(t, getErr, "missing replay live key %s on follower", name)
		require.True(t, bytes.Equal(want, got), "replay live key %s mismatch", name)
	}
}

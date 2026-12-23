package ssqueue_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/adapters/ssqueue"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestCancelGroupO1RoutingAcrossMultiShardCluster(t *testing.T) {
	const numQueueShards = 12
	tc := newSSQueueTCPCluster(t, 3, 1, numQueueShards, 2)
	ctx := tc.ctx

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, numQueueShards)
	shardIDs := tc.client.QueueShardIDs()
	require.Len(t, shardIDs, numQueueShards)

	// Intercept MsgQueueCancelGroup RPCs across all nodes to measure exact
	// per-shard RPC fan-out.
	var (
		rpcMu      sync.Mutex
		rpcByShard = make(map[uint32]int)
	)
	resetRPCCounts := func() {
		rpcMu.Lock()
		clear(rpcByShard)
		rpcMu.Unlock()
	}
	snapshotRPCCounts := func() map[uint32]int {
		rpcMu.Lock()
		defer rpcMu.Unlock()
		out := make(map[uint32]int, len(rpcByShard))
		for k, v := range rpcByShard {
			out[k] = v
		}
		return out
	}

	tc.handlerMu.Lock()
	for _, nid := range tc.nodeOrder {
		orig := tc.handlers[nid]
		tc.handlers[nid] = func(hctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID == cluster.MsgQueueCancelGroup {
				if req, err := cluster.DecodeQueueCancelGroupReq(payload); err == nil {
					rpcMu.Lock()
					rpcByShard[req.Header.ShardID]++
					rpcMu.Unlock()
				}
			}
			return orig(hctx, msgID, payload)
		}
	}
	tc.handlerMu.Unlock()

	type shardSnap struct {
		cancelWALOps int
		tombstones   int64
	}
	snapshotShards := func() map[uint32]shardSnap {
		curTbl := tc.coord.Table()
		out := make(map[uint32]shardSnap, len(shardIDs))
		for _, sid := range shardIDs {
			sr, ok := curTbl.Shard(sid)
			require.True(t, ok)
			node := tc.nodes[sr.Primary]
			dbg, ok := node.ShardDebug(sid)
			require.True(t, ok)
			rep := node.Replica(sid)
			require.NotNil(t, rep)
			recs, _ := rep.Tail().Range(1, 16<<20)
			cancelOps := 0
			for _, rec := range recs {
				if rec.Type != wal.RecPartitionBatch {
					continue
				}
				env, err := partition.DecodeEnvelope(rec.Payload, false)
				require.NoError(t, err)
				ops, err := queueengine.DecodeBatchOps(env.Payload)
				require.NoError(t, err)
				for _, op := range ops {
					if op.Kind == queueengine.OpCancelGroup {
						cancelOps++
					}
				}
			}
			out[sid] = shardSnap{
				cancelWALOps: cancelOps,
				tombstones:   dbg.RunIndexTombstones,
			}
		}
		return out
	}

	// Wait for all queue shards to finish committing their initial epoch barrier
	// and stabilizing replication so boot-time barriers do not perturb LSN deltas.
	require.Eventually(t, func() bool {
		curTbl := tc.coord.Table()
		for _, sid := range shardIDs {
			sr, ok := curTbl.Shard(sid)
			if !ok || sr.Primary == "" || len(sr.InSync) < 2 || sr.MinCommittedTerm < sr.Term {
				return false
			}
			dbg, ok := tc.nodes[sr.Primary].ShardDebug(sid)
			if !ok || !dbg.Open || dbg.Fenced || dbg.CommittedLSN < 1 || dbg.AppliedLSN < dbg.CommittedLSN {
				return false
			}
			if len(dbg.Peers) == 0 {
				return false
			}
			for _, p := range dbg.Peers {
				if !p.InSync || p.AckedLSN < dbg.CommittedLSN {
					return false
				}
			}
		}
		return true
	}, 10*time.Second, 20*time.Millisecond, "all queue shards must finish initial epoch barrier and sync")

	routeShard := func(scopeL4 [16]byte) uint32 {
		sr, ok := tbl.RouteQueueGroup(scopeL4)
		require.True(t, ok)
		return sr.ShardID
	}

	jobPromoteShard := routeShard(ssqueue.SystemScopeID("job-promote"))
	pauseShard := routeShard(ssqueue.SystemScopeID(queue.KindPause))

	// Find a function shard distinct from both "job-promote" and "pause".
	var fnShard uint32
	for _, sid := range shardIDs {
		if sid != jobPromoteShard && sid != pauseShard {
			fnShard = sid
			break
		}
	}
	require.NotZero(t, fnShard)

	// Executor A enqueues items; Executor B is a separate Shard instance that
	// has never seen any enqueue (proves cross-executor static routing).
	shA, err := ssqueue.NewCluster(
		ssqueue.NewClusterQueueClient(tc.client),
		ssqueue.NewClusterKVBackend(tc.client),
		ssqueue.WithClock(tc.clk),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shA.Close()) })

	shB, err := ssqueue.NewCluster(
		ssqueue.NewClusterQueueClient(tc.client),
		ssqueue.NewClusterKVBackend(tc.client),
		ssqueue.WithClock(tc.clk),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shB.Close()) })

	acctID, envID := uuid.New(), uuid.New()
	now := tc.clk.Now()

	t.Run("scoped_cancel_routes_o1_and_cancels_regular_and_system_items_cross_executor", func(t *testing.T) {
		fnID := findUUIDForQueueShard(t, tbl, fnShard, 1001)
		fnPromoteQueue := fmt.Sprintf("job-promote:%s", fnID)
		sharedPromoteQueue := "job-promote"
		pauseQueue := queue.KindPause

		scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
		runID := ulid.Make()

		// Enqueue 4 items for the same run across regular + all standard run-scoped system queues.
		_, err := shA.EnqueueItem(ctx, queue.QueueItem{
			ID:          "o1-regular",
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, runID, "o1-regular", queue.KindEdge),
		}, now.Add(time.Minute), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		for _, sysSpec := range []struct {
			id    string
			qname string
			kind  string
		}{
			{"o1-fn-promote", fnPromoteQueue, queue.KindJobPromote},
			{"o1-shared-promote", sharedPromoteQueue, queue.KindJobPromote},
			{"o1-pause", pauseQueue, queue.KindPause},
		} {
			qn := sysSpec.qname
			it := makeItem(acctID, envID, fnID, runID, sysSpec.id, sysSpec.kind)
			it.QueueName = &qn
			_, err := shA.EnqueueItem(ctx, queue.QueueItem{
				ID:          sysSpec.id,
				FunctionID:  fnID,
				WorkspaceID: envID,
				QueueName:   &qn,
				Data:        it,
			}, now.Add(time.Minute), queue.EnqueueOpts{PassthroughJobId: true})
			require.NoError(t, err)
		}

		cntBefore, err := shB.OutstandingJobCount(ctx, scope, runID)
		require.NoError(t, err)
		require.Equal(t, 4, cntBefore)

		expectedShards := map[uint32]bool{
			routeShard([16]byte(fnID)):                     true,
			routeShard(ssqueue.SystemScopeID(fnPromoteQueue)): true,
			jobPromoteShard: true,
			pauseShard:      true,
		}
		require.Less(t, len(expectedShards), numQueueShards, "O(1) target shards must be strictly smaller than total shards")

		before := snapshotShards()
		resetRPCCounts()

		// Cancel from Executor B (separate Shard instance).
		require.NoError(t, shB.CancelGroup(ctx, runID, scope))

		rpcs := snapshotRPCCounts()
		require.Len(t, rpcs, len(expectedShards), "CancelGroup must only send RPCs to deduplicated target shards")
		for sid := range expectedShards {
			require.Equal(t, 1, rpcs[sid], "each target shard must receive exactly 1 CancelGroup RPC")
		}

		after := snapshotShards()
		for _, sid := range shardIDs {
			cancelDelta := after[sid].cancelWALOps - before[sid].cancelWALOps
			tombDelta := after[sid].tombstones - before[sid].tombstones
			if expectedShards[sid] {
				require.Equal(t, 1, cancelDelta, "target shard %d must record exactly 1 OpCancelGroup WAL write", sid)
			} else {
				require.Zero(t, rpcs[sid], "untouched shard %d must receive 0 CancelGroup RPCs", sid)
				require.Zero(t, cancelDelta, "untouched shard %d must record 0 OpCancelGroup WAL writes", sid)
				require.Zero(t, tombDelta, "untouched shard %d must record 0 tombstones", sid)
			}
		}

		cntAfter, err := shB.OutstandingJobCount(ctx, scope, runID)
		require.NoError(t, err)
		require.Zero(t, cntAfter, "all regular and system-queue items for runID must be canceled")
	})

	t.Run("colliding_fn_and_system_queue_shards_deduplicate", func(t *testing.T) {
		// Pick a FunctionID that hashes to the EXACT same shard as "job-promote".
		fnID := findUUIDForQueueShard(t, tbl, jobPromoteShard, 2002)
		fnPromoteQueue := fmt.Sprintf("job-promote:%s", fnID)
		scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
		runID := ulid.Make()

		_, err := shA.EnqueueItem(ctx, queue.QueueItem{
			ID:          "dedup-reg",
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, runID, "dedup-reg", queue.KindEdge),
		}, now.Add(time.Minute), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		expectedShards := map[uint32]bool{
			jobPromoteShard:                                true,
			routeShard(ssqueue.SystemScopeID(fnPromoteQueue)): true,
			pauseShard:                                     true,
		}

		before := snapshotShards()
		resetRPCCounts()

		require.NoError(t, shB.CancelGroup(ctx, runID, scope))

		rpcs := snapshotRPCCounts()
		require.Len(t, rpcs, len(expectedShards), "colliding fnID and job-promote scopes must deduplicate")
		require.Equal(t, 1, rpcs[jobPromoteShard], "colliding shard must receive only 1 RPC")

		after := snapshotShards()
		for _, sid := range shardIDs {
			cancelDelta := after[sid].cancelWALOps - before[sid].cancelWALOps
			if expectedShards[sid] {
				require.Equal(t, 1, cancelDelta)
			} else {
				require.Zero(t, cancelDelta)
			}
		}
	})

	t.Run("custom_dynamic_system_queue_observed_on_shard_is_included_in_o1_routing", func(t *testing.T) {
		fnID := findUUIDForQueueShard(t, tbl, fnShard, 3003)
		scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
		runID := ulid.Make()

		// Find a custom system queue name that maps to a shard distinct from
		// fnID, job-promote, job-promote:<fnID>, and pause.
		fnPromoteShard := routeShard(ssqueue.SystemScopeID(fmt.Sprintf("job-promote:%s", fnID)))
		var customQueueName string
		var customShard uint32
		for i := range 200 {
			cand := fmt.Sprintf("custom-run-sys-%d", i)
			sid := routeShard(ssqueue.SystemScopeID(cand))
			if sid != fnShard && sid != jobPromoteShard && sid != pauseShard && sid != fnPromoteShard {
				customQueueName = cand
				customShard = sid
				break
			}
		}
		require.NotEmpty(t, customQueueName)

		shDyn, err := ssqueue.NewCluster(
			ssqueue.NewClusterQueueClient(tc.client),
			ssqueue.NewClusterKVBackend(tc.client),
			ssqueue.WithClock(tc.clk),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, shDyn.Close()) })

		_, err = shDyn.EnqueueItem(ctx, queue.QueueItem{
			ID:          "dyn-regular",
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, runID, "dyn-regular", queue.KindEdge),
		}, now.Add(time.Minute), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		it := makeItem(acctID, envID, fnID, runID, "dyn-custom-sys", "custom-sys")
		it.QueueName = &customQueueName
		_, err = shDyn.EnqueueItem(ctx, queue.QueueItem{
			ID:          "dyn-custom-sys",
			FunctionID:  fnID,
			WorkspaceID: envID,
			QueueName:   &customQueueName,
			Data:        it,
		}, now.Add(time.Minute), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		expectedShards := map[uint32]bool{
			fnShard:         true,
			fnPromoteShard:  true,
			jobPromoteShard: true,
			pauseShard:      true,
			customShard:     true,
		}

		before := snapshotShards()
		resetRPCCounts()

		require.NoError(t, shDyn.CancelGroup(ctx, runID, scope))

		rpcs := snapshotRPCCounts()
		require.Len(t, rpcs, len(expectedShards))
		require.Equal(t, 1, rpcs[customShard], "dynamically observed run-scoped system queue must be targeted")

		after := snapshotShards()
		for _, sid := range shardIDs {
			cancelDelta := after[sid].cancelWALOps - before[sid].cancelWALOps
			if expectedShards[sid] {
				require.Equal(t, 1, cancelDelta)
			} else {
				require.Zero(t, cancelDelta)
			}
		}

		cntAfter, err := shDyn.OutstandingJobCount(ctx, scope, runID)
		require.NoError(t, err)
		require.Zero(t, cntAfter)
	})

	t.Run("scopeless_and_custom_bucketFn_fall_back_to_all_shard_fanout", func(t *testing.T) {
		// 1. Scopeless CancelGroup fans out to all 12 shards.
		fnID := findUUIDForQueueShard(t, tbl, fnShard, 4004)
		scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}
		runNoScope := ulid.Make()
		_, err := shA.EnqueueItem(ctx, queue.QueueItem{
			ID:          "scopeless-item",
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, runNoScope, "scopeless-item", queue.KindEdge),
		}, now.Add(time.Minute), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		before := snapshotShards()
		resetRPCCounts()
		require.NoError(t, shB.CancelGroup(ctx, runNoScope))

		rpcs := snapshotRPCCounts()
		require.Len(t, rpcs, numQueueShards, "scopeless CancelGroup must fan out across all shards")
		after := snapshotShards()
		for _, sid := range shardIDs {
			require.Equal(t, 1, rpcs[sid])
			require.Equal(t, 1, after[sid].cancelWALOps-before[sid].cancelWALOps)
		}
		cnt, err := shB.OutstandingJobCount(ctx, scope, runNoScope)
		require.NoError(t, err)
		require.Zero(t, cnt)

		// 2. Custom WithBucketFunc remapping fnID -> customL4 on a completely different shard
		//    must still fan out across all shards and cancel the remapped item.
		var remappedShard uint32
		for _, sid := range shardIDs {
			if sid != fnShard && sid != jobPromoteShard && sid != pauseShard {
				remappedShard = sid
				break
			}
		}
		require.NotZero(t, remappedShard)
		customL4 := findUUIDForQueueShard(t, tbl, remappedShard, 5005)

		shCustom, err := ssqueue.NewCluster(
			ssqueue.NewClusterQueueClient(tc.client),
			ssqueue.NewClusterKVBackend(tc.client),
			ssqueue.WithClock(tc.clk),
			ssqueue.WithBucketFunc(func(_ context.Context, _ queue.QueueItem, def ssqueue.BucketKey) ssqueue.BucketKey {
				def.Scope.L4 = [16]byte(customL4)
				return def
			}),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, shCustom.Close()) })

		runCustom := ulid.Make()
		_, err = shCustom.EnqueueItem(ctx, queue.QueueItem{
			ID:          "custom-bucket-item",
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, runCustom, "custom-bucket-item", queue.KindEdge),
		}, now.Add(time.Minute), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		resetRPCCounts()
		require.NoError(t, shCustom.CancelGroup(ctx, runCustom, scope))
		require.Len(t, snapshotRPCCounts(), numQueueShards, "bucketFn shard must fan out across all shards")

		cnt, err = shCustom.OutstandingJobCount(ctx, scope, runCustom)
		require.NoError(t, err)
		require.Zero(t, cnt, "bucketFn-remapped item must be canceled")
	})

	t.Run("cross_executor_kind_to_queue_mapping_cancels_o1", func(t *testing.T) {
		fnID := findUUIDForQueueShard(t, tbl, fnShard, 6006)
		fnPromoteShard := routeShard(ssqueue.SystemScopeID(fmt.Sprintf("job-promote:%s", fnID)))
		scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}

		// Pick two custom mapped system queue names that hash to shards distinct
		// from fnShard, fnPromoteShard, jobPromoteShard, and pauseShard.
		baseUsed := map[uint32]bool{
			fnShard:         true,
			fnPromoteShard:  true,
			jobPromoteShard: true,
			pauseShard:      true,
		}
		var (
			mappedPauseName  string
			mappedPauseShard uint32
			mappedSleepName  string
			mappedSleepShard uint32
		)
		for i := range 300 {
			cand := fmt.Sprintf("mapped-pause-q-%d", i)
			sid := routeShard(ssqueue.SystemScopeID(cand))
			if !baseUsed[sid] {
				mappedPauseName = cand
				mappedPauseShard = sid
				baseUsed[sid] = true
				break
			}
		}
		for i := range 300 {
			cand := fmt.Sprintf("mapped-sleep-q-%d", i)
			sid := routeShard(ssqueue.SystemScopeID(cand))
			if !baseUsed[sid] {
				mappedSleepName = cand
				mappedSleepShard = sid
				baseUsed[sid] = true
				break
			}
		}
		require.NotEmpty(t, mappedPauseName)
		require.NotEmpty(t, mappedSleepName)

		kindMapping := map[string]string{
			queue.KindPause: mappedPauseName,
			queue.KindSleep: mappedSleepName,
		}

		// Executor A enqueues items; fresh Executor B shares the same QueueOptions
		// (WithKindToQueueMapping) and has NEVER enqueued anything.
		shMapA, err := ssqueue.NewCluster(
			ssqueue.NewClusterQueueClient(tc.client),
			ssqueue.NewClusterKVBackend(tc.client),
			ssqueue.WithClock(tc.clk),
			ssqueue.WithQueueOptions(queue.WithKindToQueueMapping(kindMapping)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, shMapA.Close()) })

		shMapB, err := ssqueue.NewCluster(
			ssqueue.NewClusterQueueClient(tc.client),
			ssqueue.NewClusterKVBackend(tc.client),
			ssqueue.WithClock(tc.clk),
			ssqueue.WithQueueOptions(queue.WithKindToQueueMapping(kindMapping)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, shMapB.Close()) })

		runID := ulid.Make()
		_, err = shMapA.EnqueueItem(ctx, queue.QueueItem{
			ID:          "kmap-regular",
			FunctionID:  fnID,
			WorkspaceID: envID,
			Data:        makeItem(acctID, envID, fnID, runID, "kmap-regular", queue.KindEdge),
		}, now.Add(time.Minute), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		for _, spec := range []struct {
			id    string
			qname string
			kind  string
		}{
			{"kmap-pause", mappedPauseName, queue.KindPause},
			{"kmap-sleep", mappedSleepName, queue.KindSleep},
		} {
			qn := spec.qname
			it := makeItem(acctID, envID, fnID, runID, spec.id, spec.kind)
			it.QueueName = &qn
			_, err := shMapA.EnqueueItem(ctx, queue.QueueItem{
				ID:          spec.id,
				FunctionID:  fnID,
				WorkspaceID: envID,
				QueueName:   &qn,
				Data:        it,
			}, now.Add(time.Minute), queue.EnqueueOpts{PassthroughJobId: true})
			require.NoError(t, err)
		}

		cntBefore, err := shMapB.OutstandingJobCount(ctx, scope, runID)
		require.NoError(t, err)
		require.Equal(t, 3, cntBefore)

		expectedShards := map[uint32]bool{
			fnShard:          true,
			fnPromoteShard:   true,
			jobPromoteShard:  true,
			pauseShard:       true,
			mappedPauseShard: true,
			mappedSleepShard: true,
		}
		require.Less(t, len(expectedShards), numQueueShards)

		before := snapshotShards()
		resetRPCCounts()

		// Cancel from fresh Executor B without any local enqueue history.
		require.NoError(t, shMapB.CancelGroup(ctx, runID, scope))

		rpcs := snapshotRPCCounts()
		require.Len(t, rpcs, len(expectedShards), "CancelGroup must target only O(1) shards including KindToQueueMapping queues")
		require.Equal(t, 1, rpcs[mappedPauseShard])
		require.Equal(t, 1, rpcs[mappedSleepShard])

		after := snapshotShards()
		for _, sid := range shardIDs {
			cancelDelta := after[sid].cancelWALOps - before[sid].cancelWALOps
			if expectedShards[sid] {
				require.Equal(t, 1, cancelDelta, "target shard %d must record 1 OpCancelGroup WAL write", sid)
			} else {
				require.Zero(t, rpcs[sid], "untouched shard %d must receive 0 RPCs", sid)
				require.Zero(t, cancelDelta, "untouched shard %d must record 0 OpCancelGroup WAL writes", sid)
			}
		}

		cntAfter, err := shMapB.OutstandingJobCount(ctx, scope, runID)
		require.NoError(t, err)
		require.Zero(t, cntAfter, "all regular and KindToQueueMapping items must be canceled cross-executor")
	})

	t.Run("dyn_run_sys_overflow_falls_back_to_all_shard_fanout", func(t *testing.T) {
		fnID := findUUIDForQueueShard(t, tbl, fnShard, 7007)
		scope := queue.Scope{AccountID: acctID, EnvID: envID, FunctionID: fnID}

		shOverflow, err := ssqueue.NewCluster(
			ssqueue.NewClusterQueueClient(tc.client),
			ssqueue.NewClusterKVBackend(tc.client),
			ssqueue.WithClock(tc.clk),
		)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, shOverflow.Close()) })

		// Enqueue 17 distinct unknown custom run-scoped system queues (> maxDynamicRunSysScopes=16)
		// to trigger dynRunSysOverflow.
		seedRun := ulid.Make()
		for i := range 17 {
			qn := fmt.Sprintf("overflow-custom-sys-%d", i)
			it := makeItem(acctID, envID, fnID, seedRun, fmt.Sprintf("ovf-seed-%d", i), "custom")
			it.QueueName = &qn
			_, err := shOverflow.EnqueueItem(ctx, queue.QueueItem{
				ID:          fmt.Sprintf("ovf-seed-%d", i),
				FunctionID:  fnID,
				WorkspaceID: envID,
				QueueName:   &qn,
				Data:        it,
			}, now.Add(time.Minute), queue.EnqueueOpts{PassthroughJobId: true})
			require.NoError(t, err)
		}

		// Enqueue an 18th unknown system queue item for a new run and cancel with explicit scope.
		targetRun := ulid.Make()
		q18 := "overflow-custom-sys-18"
		it18 := makeItem(acctID, envID, fnID, targetRun, "ovf-target-sys", "custom")
		it18.QueueName = &q18
		_, err = shOverflow.EnqueueItem(ctx, queue.QueueItem{
			ID:          "ovf-target-sys",
			FunctionID:  fnID,
			WorkspaceID: envID,
			QueueName:   &q18,
			Data:        it18,
		}, now.Add(time.Minute), queue.EnqueueOpts{PassthroughJobId: true})
		require.NoError(t, err)

		before := snapshotShards()
		resetRPCCounts()

		require.NoError(t, shOverflow.CancelGroup(ctx, targetRun, scope))

		rpcs := snapshotRPCCounts()
		require.Len(t, rpcs, numQueueShards, "overflowed dynRunSysScopes must safely fall back to full-cluster fan-out")
		after := snapshotShards()
		for _, sid := range shardIDs {
			require.Equal(t, 1, rpcs[sid])
			require.Equal(t, 1, after[sid].cancelWALOps-before[sid].cancelWALOps)
		}

		cntAfter, err := shOverflow.OutstandingJobCount(ctx, scope, targetRun)
		require.NoError(t, err)
		require.Zero(t, cntAfter, "item on 18th unknown system queue must be canceled via overflow fallback")
	})
}

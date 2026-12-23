package cluster

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestQueueCancelGroupMultiScopeRoutingAndDedup(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 8, 2)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 8)
	tbl := tc.coord.Table()

	// Wrap every node handler to count MsgQueueCancelGroup RPCs per ShardID
	// and optionally inject a one-shot NotPrimary error on a target shard.
	var (
		rpcMu        sync.Mutex
		rpcByShard   = make(map[uint32]int)
		injectShard  atomic.Uint32
		injectArmed  atomic.Bool
		injectedOnce atomic.Bool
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
			if msgID == MsgQueueCancelGroup {
				req, err := DecodeQueueCancelGroupReq(payload)
				if err == nil {
					if injectArmed.Load() && req.Header.ShardID == injectShard.Load() && injectArmed.CompareAndSwap(true, false) {
						injectedOnce.Store(true)
						curTbl := tc.coord.Table()
						sr, _ := curTbl.Shard(req.Header.ShardID)
						respBytes, encErr := EncodeQueueCancelGroupResp(QueueCancelGroupResp{
							Err: EncodeWireError(&NotPrimaryError{
								ShardID:      req.Header.ShardID,
								PrimaryNode:  sr.Primary,
								PrimaryAddr:  tc.addrs[sr.Primary],
								Epoch:        sr.Epoch,
								TableVersion: curTbl.Version,
							}),
						})
						return msgID, respBytes, encErr
					}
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
	snapshotPrimaryShards := func() map[uint32]shardSnap {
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
	// and syncing followers so boot-time barriers do not perturb LSN deltas.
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
	}, 10*time.Second, 20*time.Millisecond, "all queue shards must commit initial epoch barrier and sync followers")

	// Pick scopes that deterministically route to distinct shards, plus two
	// distinct scopes (g0a, g0b) that collide on shardIDs[0].
	g0a := findQueueGroupForShard(t, tbl, shardIDs[0], 101)
	g0b := findQueueGroupForShard(t, tbl, shardIDs[0], 202)
	require.NotEqual(t, g0a, g0b)
	g3 := findQueueGroupForShard(t, tbl, shardIDs[3], 303)
	g5 := findQueueGroupForShard(t, tbl, shardIDs[5], 404)

	nowMS := tc.clk.NowMS()

	t.Run("same_shard_scopes_deduplicate_to_single_rpc", func(t *testing.T) {
		gid := testBytes16(0x11)
		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: makeQueuePointerForGroup(g0a, 1, 1),
			ItemID:  []byte("dedup-item-a"),
			GroupID: gid,
			AtMS:    nowMS + 60_000,
			Payload: []byte("a"),
		})
		require.NoError(t, err)
		_, err = c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: makeQueuePointerForGroup(g0b, 1, 2),
			ItemID:  []byte("dedup-item-b"),
			GroupID: gid,
			AtMS:    nowMS + 60_000,
			Payload: []byte("b"),
		})
		require.NoError(t, err)

		before := snapshotPrimaryShards()
		resetRPCCounts()

		require.NoError(t, c.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID:          gid,
			GroupScope:       g0a,
			ExtraGroupScopes: [][16]byte{g0b, g0a},
		}))

		rpcs := snapshotRPCCounts()
		require.Equal(t, map[uint32]int{shardIDs[0]: 1}, rpcs, "colliding scopes must deduplicate to 1 RPC on shard 0")

		after := snapshotPrimaryShards()
		for _, sid := range shardIDs {
			delta := after[sid].cancelWALOps - before[sid].cancelWALOps
			tombDelta := after[sid].tombstones - before[sid].tombstones
			if sid == shardIDs[0] {
				require.Equal(t, 1, delta, "target shard must record exactly 1 OpCancelGroup WAL entry")
			} else {
				require.Zero(t, delta, "untouched shard %d must record 0 OpCancelGroup WAL writes", sid)
				require.Zero(t, tombDelta, "untouched shard %d must record 0 group tombstones", sid)
			}
		}

		rem, err := c.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{GroupID: gid})
		require.NoError(t, err)
		require.Empty(t, rem.Items)
	})

	t.Run("multi_shard_o1_routing_with_dedup_and_not_primary_retry", func(t *testing.T) {
		gid := testBytes16(0x22)
		for _, spec := range []struct {
			scope [16]byte
			id    string
		}{
			{g0a, "multi-s0"},
			{g3, "multi-s3"},
			{g5, "multi-s5-untouched"},
		} {
			_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: makeQueuePointerForGroup(spec.scope, 1, 10),
				ItemID:  []byte(spec.id),
				GroupID: gid,
				AtMS:    nowMS + 60_000,
				Payload: []byte(spec.id),
			})
			require.NoError(t, err)
		}

		// Arm a one-shot NotPrimary error on shardIDs[3] to verify retry works
		// cleanly on multi-scope routed fan-out.
		injectShard.Store(shardIDs[3])
		injectedOnce.Store(false)
		injectArmed.Store(true)

		before := snapshotPrimaryShards()
		resetRPCCounts()

		require.NoError(t, c.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID:          gid,
			GroupScope:       g0a,
			ExtraGroupScopes: [][16]byte{g0b, g3},
		}))
		require.True(t, injectedOnce.Load(), "NotPrimary retry path should have been exercised")

		rpcs := snapshotRPCCounts()
		require.Equal(t, map[uint32]int{
			shardIDs[0]: 1,
			shardIDs[3]: 1,
		}, rpcs, "must send exactly 1 RPC per distinct target shard")

		after := snapshotPrimaryShards()
		for _, sid := range shardIDs {
			delta := after[sid].cancelWALOps - before[sid].cancelWALOps
			tombDelta := after[sid].tombstones - before[sid].tombstones
			if sid == shardIDs[0] || sid == shardIDs[3] {
				require.Equal(t, 1, delta, "target shard %d must record exactly 1 OpCancelGroup WAL entry", sid)
			} else {
				require.Zero(t, delta, "untouched shard %d must record 0 OpCancelGroup WAL writes", sid)
				require.Zero(t, tombDelta)
			}
		}

		// Items on shards 0 and 3 are canceled; shard 5 item remains live.
		rem, err := c.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{GroupID: gid})
		require.NoError(t, err)
		require.Len(t, rem.Items, 1)
		require.Equal(t, g5, rem.Items[0].Pointer.Scope.L4)

		// ExtraGroupScopes-only (zero GroupScope) routes to shard 5 in 1 RPC.
		before = snapshotPrimaryShards()
		resetRPCCounts()
		require.NoError(t, c.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID:          gid,
			ExtraGroupScopes: [][16]byte{{}, g5},
		}))
		require.Equal(t, map[uint32]int{shardIDs[5]: 1}, snapshotRPCCounts())
		after = snapshotPrimaryShards()
		for _, sid := range shardIDs {
			delta := after[sid].cancelWALOps - before[sid].cancelWALOps
			if sid == shardIDs[5] {
				require.Equal(t, 1, delta)
			} else {
				require.Zero(t, delta)
			}
		}

		rem, err = c.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{GroupID: gid})
		require.NoError(t, err)
		require.Empty(t, rem.Items)
	})

	t.Run("zero_scopes_still_fan_out_to_all_shards", func(t *testing.T) {
		gid := testBytes16(0x33)
		for _, sc := range [][16]byte{g0a, g3, g5} {
			_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: makeQueuePointerForGroup(sc, 1, 20),
				ItemID:  []byte("fanout-" + string(sc[:4])),
				GroupID: gid,
				AtMS:    nowMS + 60_000,
				Payload: []byte("x"),
			})
			require.NoError(t, err)
		}

		before := snapshotPrimaryShards()
		resetRPCCounts()

		require.NoError(t, c.QueueCancelGroup(ctx, stqueue.CancelGroupReq{GroupID: gid}))

		rpcs := snapshotRPCCounts()
		require.Len(t, rpcs, len(shardIDs), "zero-scope CancelGroup must fan out to all shards")
		for _, sid := range shardIDs {
			require.Equal(t, 1, rpcs[sid])
		}

		after := snapshotPrimaryShards()
		for _, sid := range shardIDs {
			require.Equal(t, 1, after[sid].cancelWALOps-before[sid].cancelWALOps)
		}

		rem, err := c.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{GroupID: gid})
		require.NoError(t, err)
		require.Empty(t, rem.Items)
	})

	t.Run("nil_ctx_single_scope_does_not_panic", func(t *testing.T) {
		gid := testBytes16(0x44)
		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: makeQueuePointerForGroup(g0a, 1, 30),
			ItemID:  []byte("nil-ctx-item"),
			GroupID: gid,
			AtMS:    nowMS + 60_000,
			Payload: []byte("n"),
		})
		require.NoError(t, err)

		before := snapshotPrimaryShards()
		resetRPCCounts()

		// Intentionally pass nil context to verify single-scope fast path normalizes ctx.
		//nolint:staticcheck // SA1012: explicitly testing nil context handling
		require.NoError(t, c.QueueCancelGroup(nil, stqueue.CancelGroupReq{
			GroupID:    gid,
			GroupScope: g0a,
		}))

		require.Equal(t, map[uint32]int{shardIDs[0]: 1}, snapshotRPCCounts())
		after := snapshotPrimaryShards()
		for _, sid := range shardIDs {
			delta := after[sid].cancelWALOps - before[sid].cancelWALOps
			if sid == shardIDs[0] {
				require.Equal(t, 1, delta)
			} else {
				require.Zero(t, delta)
			}
		}

		rem, err := c.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{GroupID: gid})
		require.NoError(t, err)
		require.Empty(t, rem.Items)
	})

	t.Run("duplicate_identical_scopes_hit_single_rpc_fast_path", func(t *testing.T) {
		req := stqueue.CancelGroupReq{
			GroupID:          testBytes16(0x55),
			GroupScope:       g0a,
			ExtraGroupScopes: [][16]byte{g0a, {}, g0a},
		}
		require.Equal(t, [][16]byte{g0a}, collectNonZeroCancelScopes(req), "collectNonZeroCancelScopes must deduplicate identical scopes")

		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: makeQueuePointerForGroup(g0a, 1, 40),
			ItemID:  []byte("dup-scope-item"),
			GroupID: req.GroupID,
			AtMS:    nowMS + 60_000,
			Payload: []byte("d"),
		})
		require.NoError(t, err)

		before := snapshotPrimaryShards()
		resetRPCCounts()

		require.NoError(t, c.QueueCancelGroup(ctx, req))

		require.Equal(t, map[uint32]int{shardIDs[0]: 1}, snapshotRPCCounts())
		after := snapshotPrimaryShards()
		for _, sid := range shardIDs {
			delta := after[sid].cancelWALOps - before[sid].cancelWALOps
			if sid == shardIDs[0] {
				require.Equal(t, 1, delta)
			} else {
				require.Zero(t, delta)
			}
		}

		rem, err := c.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{GroupID: req.GroupID})
		require.NoError(t, err)
		require.Empty(t, rem.Items)
	})

	t.Run("cold_client_transient_refresh_retry_on_multi_scope", func(t *testing.T) {
		gid := testBytes16(0x66)
		for _, spec := range []struct {
			sc [16]byte
			id string
		}{
			{g0a, "cold-retry-s0"},
			{g3, "cold-retry-s3"},
		} {
			_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: makeQueuePointerForGroup(spec.sc, 1, 50),
				ItemID:  []byte(spec.id),
				GroupID: gid,
				AtMS:    nowMS + 60_000,
				Payload: []byte("r"),
			})
			require.NoError(t, err)
		}

		// Wrap coordinator so the first RefreshTable call fails transiently
		// with no cached table on a cold client, proving resolveCancelGroupTargets
		// retries with backoff instead of failing immediately.
		flakyCoord := &transientFailRefreshCoord{
			Coordinator: tc.coord,
		}
		flakyCoord.failFirst.Store(true)

		coldClient, err := NewClient(ClientConfig{
			Coordinator:  flakyCoord,
			Transport:    tc.clientTr,
			Clock:        tc.clk,
			MaxRetries:   5,
			RetryBackoff: 5 * time.Millisecond,
		})
		require.NoError(t, err)

		before := snapshotPrimaryShards()
		resetRPCCounts()

		require.NoError(t, coldClient.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
			GroupID:          gid,
			GroupScope:       g0a,
			ExtraGroupScopes: [][16]byte{g3},
		}))
		require.GreaterOrEqual(t, flakyCoord.refreshCalls.Load(), int32(2), "cold client must retry transient RefreshTable error")

		require.Equal(t, map[uint32]int{
			shardIDs[0]: 1,
			shardIDs[3]: 1,
		}, snapshotRPCCounts())
		after := snapshotPrimaryShards()
		for _, sid := range shardIDs {
			delta := after[sid].cancelWALOps - before[sid].cancelWALOps
			if sid == shardIDs[0] || sid == shardIDs[3] {
				require.Equal(t, 1, delta)
			} else {
				require.Zero(t, delta)
			}
		}

		rem, err := c.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{GroupID: gid})
		require.NoError(t, err)
		require.Empty(t, rem.Items)
	})
}

type transientFailRefreshCoord struct {
	Coordinator
	failFirst    atomic.Bool
	refreshCalls atomic.Int32
}

func (f *transientFailRefreshCoord) Table() *Table {
	if f.refreshCalls.Load() <= 1 {
		return nil
	}
	return f.Coordinator.Table()
}

func (f *transientFailRefreshCoord) RefreshTable(ctx context.Context) (*Table, error) {
	f.refreshCalls.Add(1)
	if f.failFirst.CompareAndSwap(true, false) {
		return nil, errors.New("transient coordinator blip")
	}
	return f.Coordinator.Table(), nil
}

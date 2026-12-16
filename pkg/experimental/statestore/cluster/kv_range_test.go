package cluster

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func TestKVRangeOptionBRoutingAndScanSemantics(t *testing.T) {
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:     3,
		numRunShards: 1,
		numKVShards:  4,
		rf:           3,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	tbl := tc.coord.Table()
	var tenant [32]byte
	copy(tenant[:], "tenant-option-b-routing")

	// 1. 100 flat keys (Dir == "") spread across multiple KV shards.
	flatShards := make(map[uint32]int)
	for i := range 100 {
		k, err := kvstore.NewKey(tenant, kvstore.KindValue, "items_ns", fmt.Sprintf("flat:%03d", i))
		require.NoError(t, err)
		sr, ok := tbl.RouteKVKey(k)
		require.True(t, ok)
		flatShards[sr.ShardID]++
	}
	require.Greater(t, len(flatShards), 1, "100 flat keys should spread across multiple KV shards, got %v", flatShards)

	// 2. 100 directory keys (Dir == "vol:01J...") ALL map to the exact same slot
	// and exact same KV shard.
	const dir = "vol:01J9ABCDEF0123456789"
	routeKey, err := kvstore.DirRouteKey(tenant, kvstore.KindValue, "items_ns", dir)
	require.NoError(t, err)
	wantSlot := routeKey.Slot()
	wantRow, ok := tbl.RouteKVKey(routeKey)
	require.True(t, ok)

	wantNames := make([]string, 100)
	for i := range 100 {
		name := fmt.Sprintf("entry:%03d", i)
		if i >= 50 {
			name = fmt.Sprintf("item:%03d", i)
		}
		wantNames[i] = name
		k, kErr := kvstore.NewDirKey(tenant, kvstore.KindValue, "items_ns", dir, name)
		require.NoError(t, kErr)
		require.Equal(t, wantSlot, k.Slot(), "dir key %q must share directory slot", name)
		sr, routed := tbl.RouteKVKey(k)
		require.True(t, routed)
		require.Equal(t, wantRow.ShardID, sr.ShardID, "dir key %q must route to same KV shard", name)

		_, setErr := tc.client.KVSet(ctx, kvstore.SetReq{
			Key:   k,
			Value: fmt.Appendf(nil, "payload-%s", name),
		})
		require.NoError(t, setErr)
	}

	// Write keys in a sibling directory and flat namespace to verify isolation.
	otherDirKey, err := kvstore.NewDirKey(tenant, kvstore.KindValue, "items_ns", "vol:01J9OTHER", "entry:000")
	require.NoError(t, err)
	_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: otherDirKey, Value: []byte("other-dir")})
	require.NoError(t, err)
	flatKey, err := kvstore.NewKey(tenant, kvstore.KindValue, "items_ns", "entry:000")
	require.NoError(t, err)
	_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: flatKey, Value: []byte("flat")})
	require.NoError(t, err)

	// 3. KVRange with empty Directory fails locally with kvstore.ErrInvalidKey.
	_, err = tc.client.KVRange(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: "items_ns",
		Directory: "",
	})
	require.ErrorIs(t, err, kvstore.ErrInvalidKey)

	// Invalid range bounds / negative limit fail locally with kvstore.ErrInvalidArg.
	_, err = tc.client.KVRange(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: "items_ns",
		Directory: dir,
		Limit:     -1,
	})
	require.ErrorIs(t, err, kvstore.ErrInvalidArg)
	_, err = tc.client.KVRange(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: "items_ns",
		Directory: dir,
		Prefix:    "bad/char",
	})
	require.ErrorIs(t, err, kvstore.ErrInvalidArg)

	// 4. Full forward paginated scan (Limit = 17) returns all 100 keys in order.
	var gotForward []string
	cursor := ""
	pages := 0
	for {
		resp, rErr := tc.client.KVRange(ctx, kvstore.RangeReq{
			Tenant:    tenant,
			Kind:      kvstore.KindValue,
			Namespace: "items_ns",
			Directory: dir,
			After:     cursor,
			Limit:     17,
		})
		require.NoError(t, rErr)
		pages++
		for _, e := range resp.Entries {
			name := e.Key.PartName()
			require.Equal(t, dir, e.Key.Directory())
			require.Equal(t, fmt.Sprintf("payload-%s", name), string(e.Value))
			require.Greater(t, e.Meta.Version, uint64(0))
			gotForward = append(gotForward, name)
		}
		if !resp.HasMore {
			break
		}
		require.NotEmpty(t, resp.NextCursor)
		cursor = resp.NextCursor
	}
	require.Equal(t, wantNames, gotForward)
	require.GreaterOrEqual(t, pages, 6)

	// 5. Full reverse paginated scan (Limit = 23) returns all 100 keys in reverse order.
	wantReverse := slices.Clone(wantNames)
	slices.Reverse(wantReverse)
	var gotReverse []string
	cursor = ""
	for {
		resp, rErr := tc.client.KVRange(ctx, kvstore.RangeReq{
			Tenant:    tenant,
			Kind:      kvstore.KindValue,
			Namespace: "items_ns",
			Directory: dir,
			After:     cursor,
			Limit:     23,
			Reverse:   true,
		})
		require.NoError(t, rErr)
		for _, e := range resp.Entries {
			gotReverse = append(gotReverse, e.Key.PartName())
		}
		if !resp.HasMore {
			break
		}
		cursor = resp.NextCursor
	}
	require.Equal(t, wantReverse, gotReverse)

	// 6. Prefix filter ("entry:").
	prefResp, err := tc.client.KVRange(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: "items_ns",
		Directory: dir,
		Prefix:    "entry:",
		Limit:     100,
	})
	require.NoError(t, err)
	require.False(t, prefResp.HasMore)
	require.Len(t, prefResp.Entries, 50)
	require.Equal(t, "entry:000", prefResp.Entries[0].Key.PartName())
	require.Equal(t, "entry:049", prefResp.Entries[49].Key.PartName())

	// 7. Start, End, After, and KeysOnly.
	boundedResp, err := tc.client.KVRange(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: "items_ns",
		Directory: dir,
		Start:     "item:055",
		End:       "item:062",
		After:     "item:056",
		Limit:     100,
		KeysOnly:  true,
	})
	require.NoError(t, err)
	require.False(t, boundedResp.HasMore)
	gotBounded := make([]string, len(boundedResp.Entries))
	for i, e := range boundedResp.Entries {
		gotBounded[i] = e.Key.PartName()
		require.Nil(t, e.Value, "KeysOnly must omit values")
		require.Greater(t, e.Meta.Version, uint64(0))
	}
	require.Equal(t, []string{"item:057", "item:058", "item:059", "item:060", "item:061"}, gotBounded)
}

func TestKVRangeDurabilityFailoverAndSnapshotCatchup(t *testing.T) {
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:     4,
		numRunShards: 1,
		numKVShards:  2,
		rf:           3,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	var tenant [32]byte
	copy(tenant[:], "tenant-range-ha-durability")
	const (
		ns  = "ha_ns"
		dir = "vol:01J9DURABILITY"
	)

	routeKey, err := kvstore.DirRouteKey(tenant, kvstore.KindValue, ns, dir)
	require.NoError(t, err)
	sr, ok := tc.coord.Table().RouteKVKey(routeKey)
	require.True(t, ok)
	sid := sr.ShardID

	// Populate 50 directory entries on the owning shard.
	for i := range 50 {
		name := fmt.Sprintf("k:%03d", i)
		k, kErr := kvstore.NewDirKey(tenant, kvstore.KindValue, ns, dir, name)
		require.NoError(t, kErr)
		_, setErr := tc.client.KVSet(ctx, kvstore.SetReq{
			Key:   k,
			Value: fmt.Appendf(nil, "ha-value-%03d", i),
		})
		require.NoError(t, setErr)
	}

	// Drain primary writes into Pebble so checkpoint snapshots carry real SST state.
	kvClusterWaitUntil(t, 10*time.Second, "primary kv writes drained to pebble", func() bool {
		kv := tc.nodes[sr.Primary].KVShard(sid)
		return kv != nil && kv.EngineAppliedLSN() >= kv.CommittedLSN() && !kv.HasPendingApply()
	})

	rangeAll := func(reverse bool) []kvstore.Entry {
		resp, rErr := tc.client.KVRange(ctx, kvstore.RangeReq{
			Tenant:    tenant,
			Kind:      kvstore.KindValue,
			Namespace: ns,
			Directory: dir,
			Limit:     100,
			Reverse:   reverse,
		})
		require.NoError(t, rErr)
		require.False(t, resp.HasMore)
		return resp.Entries
	}

	baselineFwd := rangeAll(false)
	baselineRev := rangeAll(true)
	require.Len(t, baselineFwd, 50)
	require.Len(t, baselineRev, 50)

	// 1. Leader transfer to an existing InSync follower.
	var targetFollower string
	for _, peer := range sr.InSync {
		if peer != sr.Primary {
			targetFollower = peer
			break
		}
	}
	require.NotEmpty(t, targetFollower)
	require.NoError(t, tc.nodes[sr.Primary].executeTransferPrimary(ctx, sid, targetFollower))

	kvClusterWaitUntil(t, 10*time.Second, "primary transferred to follower", func() bool {
		cur, found := tc.coord.Table().Shard(sid)
		if !found || cur.Primary != targetFollower || cur.MinCommittedTerm < cur.Term {
			return false
		}
		rep := tc.nodes[targetFollower].Replica(sid)
		return rep != nil && rep.IsOpen()
	})

	require.Equal(t, baselineFwd, rangeAll(false), "forward KVRange mismatch after primary transfer")
	require.Equal(t, baselineRev, rangeAll(true), "reverse KVRange mismatch after primary transfer")

	// 2. Add the 4th node (currently not hosting sid) so it catches up via full
	// Pebble snapshot install, then transfer leadership to it and re-verify.
	curRow, ok := tc.coord.Table().Shard(sid)
	require.True(t, ok)
	var fourthNode, dropFollower string
	for _, nid := range tc.nodeOrder {
		if !slices.Contains(curRow.Replicas, nid) {
			fourthNode = nid
		} else if nid != curRow.Primary && dropFollower == "" {
			dropFollower = nid
		}
	}
	require.NotEmpty(t, fourthNode)
	require.NotEmpty(t, dropFollower)

	bulkBefore := tc.transports[fourthNode].Stats().BulkRequests

	ctrl := NewController(tc.coord, tc.nodes[curRow.Primary].ControllerConfig(ControllerConfig{
		Clock: tc.clk,
	}))
	addCmd, planned := ctrl.PlanMoveShard(tc.coord.Table(), sid, dropFollower, fourthNode)
	require.True(t, planned)
	require.Equal(t, CmdAddReplica, addCmd.Type)
	_, err = tc.coord.Propose(ctx, addCmd)
	require.NoError(t, err)

	kvClusterWaitUntil(t, 20*time.Second, "fourth node catches up via Pebble snapshot and joins InSync", func() bool {
		cur, found := tc.coord.Table().Shard(sid)
		if !found || !slices.Contains(cur.InSync, fourthNode) {
			return false
		}
		rep := tc.nodes[fourthNode].Replica(sid)
		return rep != nil && rep.Mode() == ModeFollower && !rep.NeedsCatchup()
	})
	require.Greater(t, tc.transports[fourthNode].Stats().BulkRequests, bulkBefore,
		"expected fourth node to install Pebble snapshot over bulk lane")

	// Flush a fresh status report from fourthNode so the coordinator sees
	// role=follower and needs_catchup=false before leadership transfer.
	_, err = tc.nodes[fourthNode].SendReport(ctx)
	require.NoError(t, err)

	// Transfer primary to the freshly snapshot-installed 4th node and verify KVRange.
	curRow, ok = tc.coord.Table().Shard(sid)
	require.True(t, ok)
	require.NoError(t, tc.nodes[curRow.Primary].executeTransferPrimary(ctx, sid, fourthNode))

	kvClusterWaitUntil(t, 10*time.Second, "primary transferred to snapshot-installed fourth node", func() bool {
		cur, found := tc.coord.Table().Shard(sid)
		if !found || cur.Primary != fourthNode || cur.MinCommittedTerm < cur.Term {
			return false
		}
		rep := tc.nodes[fourthNode].Replica(sid)
		return rep != nil && rep.IsOpen()
	})

	require.Equal(t, baselineFwd, rangeAll(false), "forward KVRange mismatch after Pebble snapshot install")
	require.Equal(t, baselineRev, rangeAll(true), "reverse KVRange mismatch after Pebble snapshot install")
}

func TestKVRangeLargeResponseBulkFallbackAndWireCap(t *testing.T) {
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:     3,
		numRunShards: 1,
		numKVShards:  2,
		rf:           3,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	var tenant [32]byte
	copy(tenant[:], "tenant-range-bulk-wirecap")

	// Part A: > 256 KiB total (< 4 MiB) seamlessly upgrades from control lane to CallBulk.
	const dirBulk = "vol:01J9BULKFALLBACK"
	const bulkCount = 10
	const bulkValSize = 40 << 10 // 400 KiB total > 256 KiB MaxSmallFrameBytes
	for i := range bulkCount {
		k, err := kvstore.NewDirKey(tenant, kvstore.KindValue, "bulk_ns", dirBulk, fmt.Sprintf("b:%02d", i))
		require.NoError(t, err)
		val := bytes.Repeat([]byte{byte('A' + i)}, bulkValSize)
		_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: k, Value: val})
		require.NoError(t, err)
	}

	bulkBefore := tc.clientTr.Stats().BulkRequests
	bulkResp, err := tc.client.KVRange(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: "bulk_ns",
		Directory: dirBulk,
		Limit:     100,
	})
	require.NoError(t, err)
	require.False(t, bulkResp.HasMore)
	require.Len(t, bulkResp.Entries, bulkCount)
	require.Greater(t, tc.clientTr.Stats().BulkRequests, bulkBefore,
		"KVRange > 256 KiB must automatically fall back to CallBulk")
	for i, e := range bulkResp.Entries {
		require.Equal(t, fmt.Sprintf("b:%02d", i), e.Key.PartName())
		require.Len(t, e.Value, bulkValSize)
		require.Equal(t, byte('A'+i), e.Value[0])
		require.Equal(t, byte('A'+i), e.Value[bulkValSize-1])
	}

	// Part B: > 4 MiB total enforces MaxRangeWireBytes with clean pagination.
	const dirCap = "vol:01J9WIRECAP"
	const capCount = 12
	const capValSize = 512 << 10 // 6 MiB total > 4 MiB MaxRangeWireBytes
	for i := range capCount {
		k, err := kvstore.NewDirKey(tenant, kvstore.KindValue, "bulk_ns", dirCap, fmt.Sprintf("c:%02d", i))
		require.NoError(t, err)
		val := bytes.Repeat([]byte{byte('a' + i)}, capValSize)
		_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: k, Value: val})
		require.NoError(t, err)
	}

	var got []kvstore.Entry
	cursor := ""
	pages := 0
	for {
		resp, rErr := tc.client.KVRange(ctx, kvstore.RangeReq{
			Tenant:    tenant,
			Kind:      kvstore.KindValue,
			Namespace: "bulk_ns",
			Directory: dirCap,
			After:     cursor,
			Limit:     100,
		})
		require.NoError(t, rErr)
		pages++
		require.NotEmpty(t, resp.Entries, "page %d must make forward progress", pages)
		var pageValBytes int
		for _, e := range resp.Entries {
			pageValBytes += len(e.Value)
		}
		require.LessOrEqual(t, pageValBytes, kvstore.MaxRangeWireBytes,
			"page %d value bytes (%d) exceeded MaxRangeWireBytes (%d)", pages, pageValBytes, kvstore.MaxRangeWireBytes)
		got = append(got, resp.Entries...)
		if !resp.HasMore {
			break
		}
		require.NotEmpty(t, resp.NextCursor)
		cursor = resp.NextCursor
	}
	require.GreaterOrEqual(t, pages, 2, "6 MiB directory must paginate under 4 MiB wire cap")
	require.Len(t, got, capCount)
	for i, e := range got {
		require.Equal(t, fmt.Sprintf("c:%02d", i), e.Key.PartName())
		require.Len(t, e.Value, capValSize)
		require.Equal(t, byte('a'+i), e.Value[0])
		require.Equal(t, byte('a'+i), e.Value[capValSize-1])
	}
}

func TestKVRangeMaxBytesAndLimitClamping(t *testing.T) {
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:     2,
		numRunShards: 1,
		numKVShards:  1,
		rf:           2,
		useMemEngine: true,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var tenant [32]byte
	copy(tenant[:], "tenant-range-clamp")
	const (
		ns      = "clamp_ns"
		dir     = "vol:01J9CLAMP"
		valSize = 512 << 10
		count   = 10 // 5 MiB total > 4 MiB MaxRangeWireBytes
	)
	for i := range count {
		k, err := kvstore.NewDirKey(tenant, kvstore.KindValue, ns, dir, fmt.Sprintf("k:%02d", i))
		require.NoError(t, err)
		_, err = tc.client.KVSet(ctx, kvstore.SetReq{
			Key:   k,
			Value: bytes.Repeat([]byte{byte('0' + i)}, valSize),
		})
		require.NoError(t, err)
	}

	// Negative MaxBytes fails locally with ErrInvalidArg.
	_, err := tc.client.KVRange(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: ns,
		Directory: dir,
		MaxBytes:  -1,
	})
	require.ErrorIs(t, err, kvstore.ErrInvalidArg)

	// Huge MaxBytes (> MaxRangeWireBytes and math.MaxInt) & Limit (> MaxRangeLimit
	// and math.MaxInt) clamp cleanly and paginate without hitting ErrFrameTooLarge.
	for _, tcReq := range []struct {
		name     string
		limit    int
		maxBytes int
	}{
		{name: "above_caps", limit: kvstore.MaxRangeLimit * 5, maxBytes: kvstore.MaxRangeWireBytes * 4},
		{name: "max_uint32", limit: int(math.MaxUint32), maxBytes: int(math.MaxUint32)},
		{name: "max_int", limit: math.MaxInt, maxBytes: math.MaxInt},
	} {
		t.Run(tcReq.name, func(t *testing.T) {
			var got []string
			cursor := ""
			pages := 0
			for {
				resp, rErr := tc.client.KVRange(ctx, kvstore.RangeReq{
					Tenant:    tenant,
					Kind:      kvstore.KindValue,
					Namespace: ns,
					Directory: dir,
					After:     cursor,
					Limit:     tcReq.limit,
					MaxBytes:  tcReq.maxBytes,
				})
				require.NoError(t, rErr)
				pages++
				require.NotEmpty(t, resp.Entries)
				var pageValBytes int
				for _, e := range resp.Entries {
					pageValBytes += len(e.Value)
					got = append(got, e.Key.PartName())
				}
				require.LessOrEqual(t, pageValBytes, kvstore.MaxRangeWireBytes)
				if !resp.HasMore {
					break
				}
				cursor = resp.NextCursor
			}
			require.GreaterOrEqual(t, pages, 2)
			require.Len(t, got, count)
		})
	}

	// Server-side defense-in-depth: raw MsgKVRange with wire uint32 max values
	// clamps cleanly before casting to int and returns a bounded page.
	tbl := tc.coord.Table()
	routeKey, err := kvstore.DirRouteKey(tenant, kvstore.KindValue, ns, dir)
	require.NoError(t, err)
	sr, ok := tbl.RouteKVKey(routeKey)
	require.True(t, ok)

	rawReq, err := EncodeKVRangeReq(KVRangeReq{
		Header:    ClientHeader{ShardID: sr.ShardID, Epoch: sr.Epoch, TableVersion: tbl.Version},
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: ns,
		Directory: dir,
		Limit:     math.MaxUint32,
		MaxBytes:  math.MaxUint32,
	})
	require.NoError(t, err)
	_, rawBody, rpcErr := tc.nodes[sr.Primary].HandleRPC(ctx, MsgKVRange, rawReq)
	require.NoError(t, rpcErr)
	rawResp, decErr := DecodeKVRangeResp(rawBody)
	require.NoError(t, decErr)
	require.NoError(t, DecodeWireError(rawResp.Err))
	require.True(t, rawResp.HasMore)
	require.NotEmpty(t, rawResp.Entries)
	require.Less(t, len(rawResp.Entries), count)
}

func TestKVRangeKindListRejectedBeforeRPCAndSemaphore(t *testing.T) {
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:     2,
		numRunShards: 1,
		numKVShards:  1,
		rf:           2,
		useMemEngine: true,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var tenant [32]byte
	copy(tenant[:], "tenant-range-kindlist")
	const (
		ns  = "kind_ns"
		dir = "vol:01J9KINDLIST"
	)

	// Warm routing table so any RPC count change reflects KVRange alone.
	seedKey, err := kvstore.NewDirKey(tenant, kvstore.KindValue, ns, dir, "seed")
	require.NoError(t, err)
	_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: seedKey, Value: []byte("ok")})
	require.NoError(t, err)

	// 1. Client-side: KindList and unknown kinds fail locally with ErrInvalidKey and 0 RPCs.
	before := tc.clientTr.Stats()
	for _, badKind := range []kvstore.Kind{kvstore.KindList, kvstore.Kind(0), kvstore.Kind(99)} {
		_, rErr := tc.client.KVRange(ctx, kvstore.RangeReq{
			Tenant:    tenant,
			Kind:      badKind,
			Namespace: ns,
			Directory: dir,
		})
		require.ErrorIs(t, rErr, kvstore.ErrInvalidKey)
	}
	after := tc.clientTr.Stats()
	require.Equal(t, before.ControlRequests, after.ControlRequests, "rejected KVRange kind must not send control RPC")
	require.Equal(t, before.BulkRequests, after.BulkRequests, "rejected KVRange kind must not send bulk RPC")

	// 2. Server-side: saturate kvBulkReadSem completely on the primary shard, then
	// send a raw KindList MsgKVRange. It must fail upfront with ErrInvalidKey
	// BEFORE validateKVShardAccess and BEFORE acquireKVBulkReadSem (not ErrKVBulkReadLimit).
	tbl := tc.coord.Table()
	sr, ok := tbl.RouteKVKey(seedKey)
	require.True(t, ok)
	primaryNode := tc.nodes[sr.Primary]
	primaryNode.mu.RLock()
	ms := primaryNode.replicas[sr.ShardID]
	primaryNode.mu.RUnlock()
	require.NotNil(t, ms)

	semCap := cap(ms.kvBulkReadSem)
	for range semCap {
		ms.kvBulkReadSem <- struct{}{}
	}
	defer func() {
		for range semCap {
			<-ms.kvBulkReadSem
		}
	}()

	rawReq, err := EncodeKVRangeReq(KVRangeReq{
		Header:    ClientHeader{ShardID: sr.ShardID, Epoch: sr.Epoch, TableVersion: tbl.Version},
		Tenant:    tenant,
		Kind:      kvstore.KindList,
		Namespace: ns,
		Directory: dir,
		Limit:     10,
	})
	require.NoError(t, err)
	_, rawBody, rpcErr := primaryNode.HandleRPC(ctx, MsgKVRange, rawReq)
	require.NoError(t, rpcErr)
	rawResp, decErr := DecodeKVRangeResp(rawBody)
	require.NoError(t, decErr)
	wireErr := DecodeWireError(rawResp.Err)
	require.ErrorIs(t, wireErr, kvstore.ErrInvalidKey)
	require.NotErrorIs(t, wireErr, ErrKVBulkReadLimit)
}

func TestKVRangeMaxLengthKeysAndBounds(t *testing.T) {
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:     2,
		numRunShards: 1,
		numKVShards:  2,
		rf:           2,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var tenant [32]byte
	for i := range tenant {
		tenant[i] = byte(0x80 + i)
	}
	maxNS := strings.Repeat("n", kvstore.MaxNamespaceLen)
	maxDir := strings.Repeat("d", kvstore.MaxDirectoryLen-3) + ":01"
	namePrefix := strings.Repeat("k", kvstore.MaxNameLen-2) + ":"
	name1 := namePrefix + "1"
	name2 := namePrefix + "2"
	name3 := namePrefix + "3"
	require.Len(t, maxNS, kvstore.MaxNamespaceLen)
	require.Len(t, maxDir, kvstore.MaxDirectoryLen)
	require.Len(t, name1, kvstore.MaxNameLen)
	require.Len(t, name2, kvstore.MaxNameLen)
	require.Len(t, name3, kvstore.MaxNameLen)

	for _, name := range []string{name1, name2, name3} {
		k, err := kvstore.NewDirKey(tenant, kvstore.KindValue, maxNS, maxDir, name)
		require.NoError(t, err)
		_, err = tc.client.KVSet(ctx, kvstore.SetReq{
			Key:   k,
			Value: []byte("val-" + name[len(name)-1:]),
		})
		require.NoError(t, err)
	}

	// Forward pagination with max-length NextCursor/After.
	p1, err := tc.client.KVRange(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: maxNS,
		Directory: maxDir,
		Start:     name1,
		End:       name3,
		Limit:     1,
	})
	require.NoError(t, err)
	require.True(t, p1.HasMore)
	require.Equal(t, name1, p1.NextCursor)
	require.Len(t, p1.Entries, 1)
	require.Equal(t, maxNS, p1.Entries[0].Key.Namespace())
	require.Equal(t, maxDir, p1.Entries[0].Key.Directory())
	require.Equal(t, name1, p1.Entries[0].Key.PartName())
	require.Equal(t, "val-1", string(p1.Entries[0].Value))

	p2, err := tc.client.KVRange(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: maxNS,
		Directory: maxDir,
		Start:     name1,
		End:       name3,
		After:     p1.NextCursor,
		Limit:     10,
	})
	require.NoError(t, err)
	require.False(t, p2.HasMore)
	require.Len(t, p2.Entries, 1)
	require.Equal(t, name2, p2.Entries[0].Key.PartName())
	require.Equal(t, "val-2", string(p2.Entries[0].Value))

	// Exact 128-byte Prefix match.
	prefResp, err := tc.client.KVRange(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: maxNS,
		Directory: maxDir,
		Prefix:    name3,
		Limit:     10,
	})
	require.NoError(t, err)
	require.False(t, prefResp.HasMore)
	require.Len(t, prefResp.Entries, 1)
	require.Equal(t, name3, prefResp.Entries[0].Key.PartName())
	require.Equal(t, "val-3", string(prefResp.Entries[0].Value))

	// Reverse scan with 128-byte After cursor.
	revResp, err := tc.client.KVRange(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: maxNS,
		Directory: maxDir,
		After:     name3,
		Reverse:   true,
		Limit:     10,
	})
	require.NoError(t, err)
	require.False(t, revResp.HasMore)
	require.Len(t, revResp.Entries, 2)
	require.Equal(t, name2, revResp.Entries[0].Key.PartName())
	require.Equal(t, name1, revResp.Entries[1].Key.PartName())
}

func TestKVRangeStaleLeaderRedirectAndBulkReadShedding(t *testing.T) {
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:     3,
		numRunShards: 1,
		numKVShards:  1,
		rf:           3,
		useMemEngine: true,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var tenant [32]byte
	copy(tenant[:], "tenant-range-redirect-shed")
	const (
		ns  = "redir_ns"
		dir = "vol:01J9REDIR"
	)

	for i := range 5 {
		k, err := kvstore.NewDirKey(tenant, kvstore.KindValue, ns, dir, fmt.Sprintf("k:%02d", i))
		require.NoError(t, err)
		_, err = tc.client.KVSet(ctx, kvstore.SetReq{Key: k, Value: fmt.Appendf(nil, "v-%d", i)})
		require.NoError(t, err)
	}

	routeKey, err := kvstore.DirRouteKey(tenant, kvstore.KindValue, ns, dir)
	require.NoError(t, err)
	srBefore, ok := tc.coord.Table().RouteKVKey(routeKey)
	require.True(t, ok)

	// Create a client that caches the pre-transfer routing table (pointing at srBefore.Primary).
	staleClient, err := NewClient(ClientConfig{
		Transport:    tc.clientTr,
		Seeds:        []string{tc.addrs[srBefore.Primary]},
		Clock:        tc.clk,
		MaxRetries:   10,
		RetryBackoff: 15 * time.Millisecond,
	})
	require.NoError(t, err)
	initialResp, err := staleClient.KVRange(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: ns,
		Directory: dir,
		Limit:     10,
	})
	require.NoError(t, err)
	require.Len(t, initialResp.Entries, 5)

	// Transfer leadership away from srBefore.Primary.
	var newPrimary string
	for _, peer := range srBefore.InSync {
		if peer != srBefore.Primary {
			newPrimary = peer
			break
		}
	}
	require.NotEmpty(t, newPrimary)
	require.NoError(t, tc.nodes[srBefore.Primary].executeTransferPrimary(ctx, srBefore.ShardID, newPrimary))
	kvClusterWaitUntil(t, 10*time.Second, "primary transferred for stale-leader KVRange test", func() bool {
		cur, found := tc.coord.Table().Shard(srBefore.ShardID)
		if !found || cur.Primary != newPrimary || cur.MinCommittedTerm < cur.Term {
			return false
		}
		rep := tc.nodes[newPrimary].Replica(srBefore.ShardID)
		return rep != nil && rep.IsOpen()
	})
	for _, nid := range tc.nodeOrder {
		_, _ = tc.nodes[nid].SendReport(ctx)
	}

	// staleClient still holds the old routing table -> hits old primary, receives
	// ErrNotPrimary, refreshes table, retries against newPrimary, and succeeds.
	redirectedResp, err := staleClient.KVRange(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: ns,
		Directory: dir,
		Limit:     10,
	})
	require.NoError(t, err)
	require.Equal(t, initialResp.Entries, redirectedResp.Entries)

	// 2. Bulk read semaphore saturation: transient recovery + persistent exhaustion.
	curRow, ok := tc.coord.Table().Shard(srBefore.ShardID)
	require.True(t, ok)
	primaryNode := tc.nodes[curRow.Primary]
	primaryNode.mu.RLock()
	ms := primaryNode.replicas[curRow.ShardID]
	primaryNode.mu.RUnlock()
	require.NotNil(t, ms)

	semCap := cap(ms.kvBulkReadSem)
	for range semCap {
		ms.kvBulkReadSem <- struct{}{}
	}
	releaseTimer := time.AfterFunc(35*time.Millisecond, func() {
		for range semCap {
			<-ms.kvBulkReadSem
		}
	})
	defer releaseTimer.Stop()

	var (
		wg          sync.WaitGroup
		recovered   kvstore.RangeResp
		recoverErr  error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		recovered, recoverErr = staleClient.KVRange(ctx, kvstore.RangeReq{
			Tenant:    tenant,
			Kind:      kvstore.KindValue,
			Namespace: ns,
			Directory: dir,
			Limit:     10,
		})
	}()
	wg.Wait()
	require.NoError(t, recoverErr, "Client.KVRange should retry and recover after transient kvBulkReadSem shedding")
	require.Len(t, recovered.Entries, 5)

	// Persistent saturation exhausts retries with ErrKVBulkReadLimit & ErrLimitExceeded.
	for range semCap {
		ms.kvBulkReadSem <- struct{}{}
	}
	defer func() {
		for range semCap {
			<-ms.kvBulkReadSem
		}
	}()

	shortClient, err := NewClient(ClientConfig{
		Transport:    tc.clientTr,
		Coordinator:  tc.coord,
		Clock:        tc.clk,
		MaxRetries:   2,
		RetryBackoff: 5 * time.Millisecond,
	})
	require.NoError(t, err)

	_, err = shortClient.KVRange(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: ns,
		Directory: dir,
		Limit:     10,
	})
	require.ErrorIs(t, err, ErrKVBulkReadLimit)
	require.ErrorIs(t, err, statestore.ErrLimitExceeded)
}

func TestKVRangeControlLaneShortCircuitDoesNotLatchHealth(t *testing.T) {
	tc := newKVTestCluster(t, kvClusterOpts{
		numNodes:     2,
		numRunShards: 1,
		numKVShards:  1,
		rf:           2,
		useMemEngine: true,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var tenant [32]byte
	copy(tenant[:], "tenant-range-shortcircuit")
	const (
		ns      = "sc_ns"
		dir     = "vol:01J9SC"
		valSize = 40 << 10
		count   = 10 // 400 KiB > 256 KiB MaxSmallFrameBytes
	)
	for i := range count {
		k, err := kvstore.NewDirKey(tenant, kvstore.KindValue, ns, dir, fmt.Sprintf("e:%02d", i))
		require.NoError(t, err)
		_, err = tc.client.KVSet(ctx, kvstore.SetReq{
			Key:   k,
			Value: bytes.Repeat([]byte{byte('A' + i)}, valSize),
		})
		require.NoError(t, err)
	}

	tbl := tc.coord.Table()
	routeKey, err := kvstore.DirRouteKey(tenant, kvstore.KindValue, ns, dir)
	require.NoError(t, err)
	sr, ok := tbl.RouteKVKey(routeKey)
	require.True(t, ok)

	rawReq, err := EncodeKVRangeReq(KVRangeReq{
		Header:    ClientHeader{ShardID: sr.ShardID, Epoch: sr.Epoch, TableVersion: tbl.Version},
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: ns,
		Directory: dir,
		Limit:     100,
	})
	require.NoError(t, err)

	// Direct control-lane Call hits RangeWithWireLimit early short-circuit -> tcp.ErrFrameTooLarge.
	_, _, callErr := tc.clientTr.Call(ctx, tc.addrs[sr.Primary], MsgKVRange, rawReq)
	require.ErrorIs(t, callErr, tcp.ErrFrameTooLarge)

	// Shard health MUST NOT be latched by control-lane short-circuit.
	kv := tc.nodes[sr.Primary].KVShard(sr.ShardID)
	require.NotNil(t, kv)
	require.NoError(t, kv.UnhealthyError())

	// Full Client.KVRange transparently falls back to CallBulk and succeeds.
	resp, err := tc.client.KVRange(ctx, kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: ns,
		Directory: dir,
		Limit:     100,
	})
	require.NoError(t, err)
	require.Len(t, resp.Entries, count)
	require.NoError(t, kv.UnhealthyError())
}

type kvRangeFaultEngine struct {
	kvengine.Engine
	innerRS kvengine.RangeSnapshotter
	scanErr atomic.Pointer[error]
}

func (e *kvRangeFaultEngine) NewRangeSnapshot() (kvengine.RangeSnapshot, error) {
	snap, err := e.innerRS.NewRangeSnapshot()
	if err != nil {
		return nil, err
	}
	return &kvRangeFaultSnapshot{inner: snap, scanErr: &e.scanErr}, nil
}

type kvRangeFaultSnapshot struct {
	inner   kvengine.RangeSnapshot
	scanErr *atomic.Pointer[error]
}

func (s *kvRangeFaultSnapshot) ScanRange(
	dirKey kvstore.Key,
	lower, upper string,
	lowerExclusive, keysOnly, reverse bool,
	wantValue func(name string, meta kvstore.Meta) bool,
	fn func(name string, meta kvstore.Meta, val []byte) bool,
) error {
	if ep := s.scanErr.Load(); ep != nil {
		return *ep
	}
	return s.inner.ScanRange(dirKey, lower, upper, lowerExclusive, keysOnly, reverse, wantValue, fn)
}

func (s *kvRangeFaultSnapshot) Close() error { return s.inner.Close() }

func TestKVRangeReadObservingSnapshotHealthLatch(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	var faultEng *kvRangeFaultEngine
	sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9701)), &kvCustomEngineBackend{
		KVSnapshotEngine: NewMemKVSnapshotter(nil),
		wrap: func(inner kvengine.Engine) kvengine.Engine {
			rs, ok := inner.(kvengine.RangeSnapshotter)
			require.True(t, ok, "MemEngine must implement RangeSnapshotter")
			faultEng = &kvRangeFaultEngine{Engine: inner, innerRS: rs}
			return faultEng
		},
	}, nil)
	defer func() {
		_ = sh.Close()
		_ = coord.Close()
	}()

	var tenant [32]byte
	copy(tenant[:], "tenant-obs-range")
	k, err := kvstore.NewDirKey(tenant, kvstore.KindValue, "obs_ns", "vol:obs", "item:1")
	require.NoError(t, err)
	_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte("v1")})
	require.NoError(t, err)
	require.NoError(t, sh.UnhealthyError())

	req := kvstore.RangeReq{
		Tenant:    tenant,
		Kind:      kvstore.KindValue,
		Namespace: "obs_ns",
		Directory: "vol:obs",
		Limit:     10,
	}

	// 1. Caller validation errors (ErrInvalidArg, ErrInvalidKey) and ErrTooLarge
	// MUST NOT latch shard health.
	for _, nonFatal := range []error{kvstore.ErrInvalidArg, kvstore.ErrInvalidKey, kvstore.ErrTooLarge} {
		errCopy := nonFatal
		faultEng.scanErr.Store(&errCopy)
		_, rErr := sh.Table().Range(ctx, req)
		require.ErrorIs(t, rErr, nonFatal)
		require.NoError(t, sh.UnhealthyError(), "non-fatal error %v from ScanRange must not latch UnhealthyError", nonFatal)
	}

	// 2. Fatal storage error (pebble.ErrCorruption) MUST latch shard health.
	corruptErr := fmt.Errorf("range sst checksum mismatch: %w", pebble.ErrCorruption)
	faultEng.scanErr.Store(&corruptErr)
	_, rErr := sh.Table().Range(ctx, req)
	require.ErrorIs(t, rErr, pebble.ErrCorruption)
	require.ErrorIs(t, sh.UnhealthyError(), pebble.ErrCorruption, "pebble.ErrCorruption from ScanRange must latch UnhealthyError")
}

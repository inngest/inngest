package admin_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/admin"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestTopKAndInspectTenantClusterFanoutMerge(t *testing.T) {
	// 2-node cluster with RF=2, 1 Run shard, 1 Idem shard, and 4 KV shards so
	// primaries are balanced across n1 and n2 and cluster-wide TopK / Tenant
	// inspection exercises real cross-node fan-out + topk.MergeTopK.
	tc := newTestTCPCluster(t, 2, 2, 1, 1, 4, nil)
	ctx := context.Background()
	leader, follower := tc.raftLeaderAndFollower()
	require.NotNil(t, leader)
	require.NotNil(t, follower)

	tbl := leader.coord.Table()
	require.NotNil(t, tbl)

	// Find two keys for tenant-heavy-writer whose KV shard primaries live on
	// DISTINCT nodes (n1 and n2) so we prove cross-node byte merging.
	var (
		n1Key, n2Key     kvstore.Key
		n1ShardID        uint32
		n2ShardID        uint32
		foundN1, foundN2 bool
	)
	for i := range 2000 {
		k := makeTenantKVKey(kvstore.KindValue, "tenant-heavy-writer", "blobs", fmt.Sprintf("obj-%d", i))
		sr, ok := tbl.RouteKVKey(k)
		if !ok {
			continue
		}
		if sr.Primary == "n1" && !foundN1 {
			n1Key = k
			n1ShardID = sr.ShardID
			foundN1 = true
		} else if sr.Primary == "n2" && !foundN2 {
			n2Key = k
			n2ShardID = sr.ShardID
			foundN2 = true
		}
		if foundN1 && foundN2 {
			break
		}
	}
	require.True(t, foundN1 && foundN2, "expected KV shard primaries on both n1 and n2")

	// 1. tenant-heavy-writer: 2 writes of 256 KiB on distinct nodes (512 KiB total).
	payload256K := bytes.Repeat([]byte("W"), 256<<10)
	_, err := tc.storeClient.KVSet(ctx, kvstore.SetReq{Key: n1Key, Value: payload256K, TTL: time.Hour})
	require.NoError(t, err)
	_, err = tc.storeClient.KVSet(ctx, kvstore.SetReq{Key: n2Key, Value: payload256K, TTL: time.Hour})
	require.NoError(t, err)

	// 2. tenant-hot-reader: 1 write + 30 reads of 1 KiB on one hot key.
	hotKey := makeTenantKVKey(kvstore.KindValue, "tenant-hot-reader", "cache", "hot-key-1")
	payload1K := bytes.Repeat([]byte("R"), 1024)
	_, err = tc.storeClient.KVSet(ctx, kvstore.SetReq{Key: hotKey, Value: payload1K, TTL: time.Hour})
	require.NoError(t, err)
	for range 30 {
		_, val, getErr := tc.storeClient.KVGet(ctx, hotKey)
		require.NoError(t, getErr)
		require.Len(t, val, 1024)
	}

	// 3. tenant-errors: 8 failed CAS conflicts.
	errKey := makeTenantKVKey(kvstore.KindValue, "tenant-errors", "locks", "contended")
	wrongVer := uint64(42)
	for range 8 {
		_, casErr := tc.storeClient.KVSet(ctx, kvstore.SetReq{
			Key:      errKey,
			Value:    []byte("v"),
			Expected: &wrongVer,
			TTL:      time.Hour,
		})
		require.True(t, errors.Is(casErr, kvstore.ErrConflict), "expected ErrConflict, got %v", casErr)
	}

	// 4. Run + Idem traffic for tenant-run-idem.
	runID := ulid.Make()
	_, err = tc.storeClient.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:   runID,
		Meta: statestore.RecordMeta{ID: runID, Body: []byte(`{"state":"ok"}`)},
		Keys: statestore.RecordKeys{
			GlobalKey: &statestore.GlobalKeyRef{Namespace: "tenant-run-idem", Key: "idem-key-1"},
		},
	})
	require.NoError(t, err)

	// Cluster-wide TopK fan-out across both nodes (ShardID omitted -> 0 -> all shards).
	kvTopK, err := tc.adminClient.TopK(ctx, follower.addr, admin.TopKRequest{
		TopN: 10,
		Kind: "kv",
	})
	require.NoError(t, err)
	require.Equal(t, 2, kvTopK.Nodes)
	require.Equal(t, 4, kvTopK.ShardsIncluded)
	require.Empty(t, kvTopK.NodeErrors)

	require.NotEmpty(t, kvTopK.Snapshot.TopTenantsByOps)
	require.Equal(t, "tenant-hot-reader", kvTopK.Snapshot.TopTenantsByOps[0].Tenant)
	require.GreaterOrEqual(t, kvTopK.Snapshot.TopTenantsByOps[0].EstOps, int64(31))

	require.NotEmpty(t, kvTopK.Snapshot.TopTenantsByWriteBytes)
	require.Equal(t, "tenant-heavy-writer", kvTopK.Snapshot.TopTenantsByWriteBytes[0].Tenant)
	require.GreaterOrEqual(t, kvTopK.Snapshot.TopTenantsByWriteBytes[0].EstWriteBytes, int64(512<<10))

	require.NotEmpty(t, kvTopK.Snapshot.TopTenantsByReadBytes)
	require.Equal(t, "tenant-hot-reader", kvTopK.Snapshot.TopTenantsByReadBytes[0].Tenant)
	require.GreaterOrEqual(t, kvTopK.Snapshot.TopTenantsByReadBytes[0].EstReadBytes, int64(30*1024))

	require.NotEmpty(t, kvTopK.Snapshot.TopTenantsByErrors)
	require.Equal(t, "tenant-errors", kvTopK.Snapshot.TopTenantsByErrors[0].Tenant)
	require.GreaterOrEqual(t, kvTopK.Snapshot.TopTenantsByErrors[0].EstErrors, int64(8))

	require.NotEmpty(t, kvTopK.Snapshot.TopHotKeys)
	require.Equal(t, "hot-key-1", kvTopK.Snapshot.TopHotKeys[0].Key)
	require.Equal(t, "cache", kvTopK.Snapshot.TopHotKeys[0].Namespace)

	// Single-shard TopK routes directly to n2's primary even when queried via n1's addr.
	singleShardTopK, err := tc.adminClient.TopK(ctx, tc.nodes["n1"].addr, admin.TopKRequest{
		TopN:    10,
		ShardID: int(n2ShardID),
		Tenant:  "tenant-heavy-writer",
	})
	require.NoError(t, err)
	require.Equal(t, 1, singleShardTopK.Nodes)
	require.Equal(t, 1, singleShardTopK.ShardsIncluded)
	require.Len(t, singleShardTopK.Snapshot.TopTenantsByWriteBytes, 1)
	require.Equal(t, int64(256<<10), singleShardTopK.Snapshot.TopTenantsByWriteBytes[0].EstWriteBytes)

	// SingleNode=true queries only n1 without fanning out.
	singleNodeTopK, err := tc.adminClient.TopK(ctx, tc.nodes["n1"].addr, admin.TopKRequest{
		TopN:       10,
		Tenant:     "tenant-heavy-writer",
		Kind:       "kv",
		SingleNode: true,
	})
	require.NoError(t, err)
	require.Equal(t, 1, singleNodeTopK.Nodes)
	require.Len(t, singleNodeTopK.Snapshot.TopTenantsByWriteBytes, 1)
	require.Equal(t, int64(256<<10), singleNodeTopK.Snapshot.TopTenantsByWriteBytes[0].EstWriteBytes)

	// InspectTenant cluster-wide for tenant-heavy-writer merges both nodes' 256 KiB writes -> 512 KiB
	// and does NOT include tenant-hot-reader's ops in Summary.TotalOps.
	heavyTenant, err := tc.adminClient.InspectTenant(ctx, follower.addr, admin.TenantRequest{
		Tenant: "tenant-heavy-writer",
		TopN:   10,
	})
	require.NoError(t, err)
	require.Equal(t, "tenant-heavy-writer", heavyTenant.Tenant)
	require.Equal(t, 2, heavyTenant.Nodes)
	require.Equal(t, 6, heavyTenant.ShardsIncluded)
	require.Empty(t, heavyTenant.NodeErrors)
	require.Equal(t, int64(2), heavyTenant.Summary.TotalOps)
	require.Equal(t, int64(2), heavyTenant.Summary.TotalWrites)
	require.Equal(t, int64(0), heavyTenant.Summary.TotalErrors)
	require.Equal(t, int64(512<<10), heavyTenant.Summary.TotalWriteBytes)
	require.Len(t, heavyTenant.Summary.TopHotKeys, 2)

	// InspectTenant for tenant-hot-reader verifies reads, read bytes, and hot key.
	hotTenant, err := tc.adminClient.InspectTenant(ctx, leader.addr, admin.TenantRequest{
		Tenant: "tenant-hot-reader",
		TopN:   10,
		Kind:   "kv",
	})
	require.NoError(t, err)
	require.Equal(t, int64(31), hotTenant.Summary.TotalOps)
	require.Equal(t, int64(30), hotTenant.Summary.TotalReads)
	require.Equal(t, int64(1), hotTenant.Summary.TotalWrites)
	require.Equal(t, int64(30*1024), hotTenant.Summary.TotalReadBytes)
	require.NotEmpty(t, hotTenant.Summary.TopHotKeys)
	require.Equal(t, "hot-key-1", hotTenant.Summary.TopHotKeys[0].Key)

	// InspectTenant for tenant-run-idem spans both "run" and "idem" shard kinds.
	runIdemTenant, err := tc.adminClient.InspectTenant(ctx, leader.addr, admin.TenantRequest{
		Tenant: "tenant-run-idem",
		TopN:   10,
	})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(runIdemTenant.Summary.ByKind), 2)
	require.GreaterOrEqual(t, runIdemTenant.Summary.TotalOps, int64(2))

	// InspectTenant with ShardID routes to shard primary directly.
	shardTenant, err := tc.adminClient.InspectTenant(ctx, tc.nodes["n2"].addr, admin.TenantRequest{
		Tenant:  "tenant-heavy-writer",
		ShardID: int(n1ShardID),
	})
	require.NoError(t, err)
	require.Equal(t, 1, shardTenant.Nodes)
	require.Equal(t, 1, shardTenant.ShardsIncluded)
	require.Equal(t, int64(256<<10), shardTenant.Summary.TotalWriteBytes)

	// Input validation checks.
	_, err = tc.adminClient.InspectTenant(ctx, leader.addr, admin.TenantRequest{})
	require.Error(t, err)
	_, err = tc.adminClient.TopK(ctx, leader.addr, admin.TopKRequest{Kind: "bogus"})
	require.Error(t, err)

	// Partial-node failure: close n2's TCP transport and verify TopK and
	// InspectTenant still return n1's healthy data with n2 reported in NodeErrors.
	require.NoError(t, tc.nodes["n2"].transport.Close())
	tc.adminClient.SetRPCTimeout(500 * time.Millisecond)

	partialTopK, err := tc.adminClient.TopK(ctx, tc.nodes["n1"].addr, admin.TopKRequest{
		TopN:   10,
		Tenant: "tenant-heavy-writer",
		Kind:   "kv",
	})
	require.NoError(t, err)
	require.Equal(t, 1, partialTopK.Nodes)
	require.Contains(t, partialTopK.NodeErrors, "n2")
	require.Len(t, partialTopK.Snapshot.TopTenantsByWriteBytes, 1)
	require.Equal(t, int64(256<<10), partialTopK.Snapshot.TopTenantsByWriteBytes[0].EstWriteBytes)

	partialTenant, err := tc.adminClient.InspectTenant(ctx, tc.nodes["n1"].addr, admin.TenantRequest{
		Tenant: "tenant-heavy-writer",
		Kind:   "kv",
	})
	require.NoError(t, err)
	require.Equal(t, 1, partialTenant.Nodes)
	require.Contains(t, partialTenant.NodeErrors, "n2")
	require.Equal(t, int64(256<<10), partialTenant.Summary.TotalWriteBytes)

	// All nodes unreachable returns an error.
	require.NoError(t, tc.nodes["n1"].transport.Close())
	_, err = tc.adminClient.TopK(ctx, tc.nodes["n1"].addr, admin.TopKRequest{TopN: 10})
	require.Error(t, err)
}

func TestOverCapacityTopKMergeBuildSummaryAndRender(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tr1 := topk.NewTracker(topk.TrackerOptions{Window: 5 * time.Minute, SampleRate: 1, Now: now})
	tr2 := topk.NewTracker(topk.TrackerOptions{Window: 5 * time.Minute, SampleRate: 1, Now: now})

	// Feed 180 distinct background tenants (>64 Space-Saving capacity) on both
	// trackers so eviction slots accumulate non-zero upper-bound errors.
	for i := range 180 {
		ten := fmt.Sprintf("bg-tenant-%03d", i)
		for range 5 {
			tr1.Record(now, topk.Event{
				Tenant:     ten,
				Namespace:  "ns",
				Key:        fmt.Sprintf("k-%d", i),
				ShardKind:  "kv",
				IsWrite:    true,
				WriteBytes: 256,
			})
			tr2.Record(now, topk.Event{
				Tenant:    ten,
				Namespace: "ns",
				Key:       fmt.Sprintf("k-%d", i),
				ShardKind: "kv",
				IsWrite:   false,
				ReadBytes: 128,
			})
		}
	}

	// Now record a target tenant that enters via eviction (inheriting non-zero
	// Space-Saving error) and then accrues known reads, writes, and errors.
	const target = "late-heavy-tenant"
	for range 20 {
		tr1.Record(now, topk.Event{
			Tenant:     target,
			Namespace:  "cache",
			Key:        "hot-late",
			ShardKind:  "kv",
			IsWrite:    true,
			WriteBytes: 1024,
		})
	}
	for range 12 {
		tr2.Record(now, topk.Event{
			Tenant:    target,
			Namespace: "cache",
			Key:       "hot-late",
			ShardKind: "kv",
			IsWrite:   false,
			ReadBytes: 512,
		})
	}
	for range 3 {
		tr1.Record(now, topk.Event{
			Tenant:    target,
			Namespace: "cache",
			Key:       "hot-late",
			ShardKind: "kv",
			IsWrite:   true,
			IsError:   true,
			ErrReason: "overlay_full",
		})
	}

	snap1 := tr1.Snapshot(now.Add(10*time.Second), topk.TopKOptions{TopN: 100})
	snap2 := tr2.Snapshot(now.Add(10*time.Second), topk.TopKOptions{TopN: 100})
	merged := topk.MergeTopK([]topk.TopKSnapshot{snap1, snap2}, topk.TopKOptions{TopN: 100})

	// Every entry in TopTenantsByOps preserves exact EstOps == EstReads + EstWrites.
	require.NotEmpty(t, merged.TopTenantsByOps)
	for _, e := range merged.TopTenantsByOps {
		require.Equal(t, e.EstReads+e.EstWrites, e.EstOps, "tenant %s EstOps must equal EstReads+EstWrites", e.Tenant)
	}

	summary := admin.BuildTenantSummary(target, merged)
	require.Equal(t, int64(35), summary.TotalOps)
	require.Equal(t, int64(12), summary.TotalReads)
	require.Equal(t, int64(23), summary.TotalWrites)
	require.Equal(t, summary.TotalReads+summary.TotalWrites, summary.TotalOps)
	require.Equal(t, int64(3), summary.TotalErrors)
	require.Greater(t, summary.TotalOpsError, int64(0), "over-capacity evicted slot should surface TotalOpsError > 0")

	var tenantOut bytes.Buffer
	require.NoError(t, admin.RenderTenant(&tenantOut, admin.ClusterTenantResult{
		Tenant:         target,
		Nodes:          2,
		ShardsIncluded: 2,
		Summary:        summary,
		Snapshot:       merged,
	}, false))
	tenantText := tenantOut.String()
	require.Contains(t, tenantText, fmt.Sprintf("total ops:         %d (upper <=%d;", summary.TotalOps, summary.TotalOps+summary.TotalOpsError))
	require.Contains(t, tenantText, "reads=12 writes=23")

	var topKOut bytes.Buffer
	require.NoError(t, admin.RenderTopK(&topKOut, admin.ClusterTopKResult{
		Nodes:          2,
		ShardsIncluded: 2,
		Snapshot:       merged,
	}, false))
	require.Contains(t, topKOut.String(), fmt.Sprintf("%d (<=%d)", summary.TotalOps, summary.TotalOps+summary.TotalOpsError))

	// Fallback consistency: when a tenant is absent from TopTenantsByOps and only
	// appears in disjoint write-bytes and read-bytes lists, BuildTenantSummary must
	// not drop read ops from TotalOps.
	fallbackSnap := topk.TopKSnapshot{
		WindowSeconds: 60,
		TopTenantsByWriteBytes: []topk.TenantTrafficEntry{{
			Tenant:             "evicted-tenant",
			ShardKind:          "kv",
			EstOps:             5,
			EstWrites:          5,
			EstWriteBytes:      5 << 10,
			EstWriteBytesError: 1 << 10,
		}},
		TopTenantsByReadBytes: []topk.TenantTrafficEntry{{
			Tenant:            "evicted-tenant",
			ShardKind:         "kv",
			EstOps:            3,
			EstReads:          3,
			EstReadBytes:      3 << 10,
			EstReadBytesError: 512,
		}},
	}
	fb := admin.BuildTenantSummary("evicted-tenant", fallbackSnap)
	require.Equal(t, int64(8), fb.TotalOps)
	require.Equal(t, int64(3), fb.TotalReads)
	require.Equal(t, int64(5), fb.TotalWrites)
	require.Equal(t, int64(5<<10), fb.TotalWriteBytes)
	require.Equal(t, int64(1<<10), fb.TotalWriteBytesError)
	require.Equal(t, int64(3<<10), fb.TotalReadBytes)
	require.Equal(t, int64(512), fb.TotalReadBytesError)
}

func TestClusterFanoutPrimariesOnlySkipsZeroPrimaryFollower(t *testing.T) {
	// 2-node RF=2 cluster with a single KV shard so one node owns the open primary
	// and the second node is a 0-primary follower.
	tc := newTestTCPCluster(t, 2, 2, 0, 0, 1, nil)
	ctx := context.Background()
	leader, _ := tc.raftLeaderAndFollower()
	require.NotNil(t, leader)

	tbl := leader.coord.Table()
	require.Len(t, tbl.KVShardIDs, 1)
	sr, ok := tbl.Shard(tbl.KVShardIDs[0])
	require.True(t, ok)

	followerID := "n1"
	if sr.Primary == "n1" {
		followerID = "n2"
	}
	followerNode := tc.nodes[followerID]

	key := makeTenantKVKey(kvstore.KindValue, "solo-tenant", "ns", "k1")
	for i := range 7 {
		_, err := tc.storeClient.KVSet(ctx, kvstore.SetReq{
			Key:   key,
			Value: []byte(fmt.Sprintf("val-%d", i)),
			TTL:   time.Hour,
		})
		require.NoError(t, err)
	}

	// Cluster-wide TopK fan-out sends PrimariesOnly=true so the 0-primary follower
	// returns ShardsIncluded=0 and does not inflate ShardsIncluded to 2.
	topKRes, err := tc.adminClient.TopK(ctx, followerNode.addr, admin.TopKRequest{
		TopN: 10,
		Kind: "kv",
	})
	require.NoError(t, err)
	require.Equal(t, 2, topKRes.Nodes)
	require.Equal(t, 1, topKRes.ShardsIncluded)
	require.Equal(t, int64(7), topKRes.Snapshot.TotalOps)

	// Cluster-wide InspectTenant likewise skips the 0-primary follower.
	tenantRes, err := tc.adminClient.InspectTenant(ctx, followerNode.addr, admin.TenantRequest{
		Tenant: "solo-tenant",
		TopN:   10,
		Kind:   "kv",
	})
	require.NoError(t, err)
	require.Equal(t, 2, tenantRes.Nodes)
	require.Equal(t, 1, tenantRes.ShardsIncluded)
	require.Equal(t, int64(7), tenantRes.Summary.TotalOps)

	// SingleNode + PrimariesOnly directly against the 0-primary follower returns 0 shards.
	directFollower, err := tc.adminClient.TopK(ctx, followerNode.addr, admin.TopKRequest{
		TopN:          10,
		Kind:          "kv",
		SingleNode:    true,
		PrimariesOnly: true,
	})
	require.NoError(t, err)
	require.Equal(t, 1, directFollower.Nodes)
	require.Equal(t, 0, directFollower.ShardsIncluded)
	require.Equal(t, int64(0), directFollower.Snapshot.TotalOps)
}

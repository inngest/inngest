package admin_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/cluster/admin"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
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

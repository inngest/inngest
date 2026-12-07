package admin_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/admin"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/raftcoord"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func sampleTable() *cluster.Table {
	return &cluster.Table{
		Version:      12,
		RF:           3,
		LeaseTTLMS:   5000,
		MaxDriftMS:   500,
		RunShardIDs:  []uint32{1},
		IdemShardIDs: []uint32{2},
		KVShardIDs:   []uint32{3},
		Nodes: map[string]cluster.NodeRow{
			"n1": {ID: "n1", Addr: "10.0.0.1:7000", AZ: "az-a", BootID: "n1-boot-abcdef", Voter: true, Weight: 100},
			"n2": {ID: "n2", Addr: "10.0.0.2:7000", AZ: "az-b", BootID: "n2-boot-123456", Voter: true, Drain: true, Weight: 100},
			"n3": {ID: "n3", Addr: "10.0.0.3:7000", AZ: "az-c", BootID: "n3-boot-789012", Voter: false, Degraded: true, Weight: 100},
		},
		Shards: map[uint32]cluster.ShardRow{
			1: {ShardID: 1, Kind: cluster.ShardKindRun, Term: 3, Epoch: 2, Primary: "n1", Replicas: []string{"n1", "n2"}, InSync: []string{"n1", "n2"}},
			2: {ShardID: 2, Kind: cluster.ShardKindIdem, Term: 2, Epoch: 1, Primary: "n2", Replicas: []string{"n2", "n1"}, InSync: []string{"n2", "n1"}},
			3: {ShardID: 3, Kind: cluster.ShardKindKV, Term: 4, Epoch: 2, Primary: "n1", Replicas: []string{"n1", "n2", "n3"}, InSync: []string{"n1", "n2"}, Expanding: []string{"n3"}},
		},
		Epochs: []cluster.PlacementEpoch{
			{EpochID: 1, StartMS: 1700000000000, Shards: []cluster.WeightedShard{{ShardID: 1, Weight: 100}}},
		},
	}
}

func sampleStatusResponse() admin.StatusResponse {
	return admin.StatusResponse{
		TableVersion: 12,
		RaftLeader:   "n1",
		RaftTerm:     5,
		RaftState:    "Leader",
		RaftMembers: []raftcoord.Member{
			{ID: "n1", RaftAddr: "10.0.0.1:7001", Addr: "10.0.0.1:7000", Suffrage: "Voter", Voter: true},
			{ID: "n2", RaftAddr: "10.0.0.2:7001", Addr: "10.0.0.2:7000", Suffrage: "Voter", Voter: true},
			{ID: "n3", RaftAddr: "10.0.0.3:7001", Addr: "10.0.0.3:7000", Suffrage: "Nonvoter", Voter: false},
		},
		Status: cluster.NodeStatus{
			NodeID:        "n1",
			Addr:          "10.0.0.1:7000",
			AZ:            "az-a",
			BootID:        "n1-boot-abcdef",
			Voter:         true,
			TableVersion:  12,
			TotalShards:   3,
			MountedShards: 3,
			OpenPrimaries: 2,
			PrimariesByKind: map[string]int{
				"run": 1,
				"kv":  1,
			},
			FollowersByKind: map[string]int{
				"idem": 1,
			},
			WAL: wal.Stats{
				Segments:         4,
				ActiveSegments:   1,
				SealedSegments:   3,
				DurableLSN:       9876,
				CurrentDiskBytes: 64 << 20,
			},
			KV: cluster.KVNodeMetrics{
				MountedShards:      1,
				OverlayBytes:       12 << 20,
				OverlayBudgetBytes: 64 << 20,
				MaxApplyLagLSN:     3,
			},
			Transport: &tcp.TransportMetricsSnapshot{
				Connections:   8,
				SentBytes:     128 << 20,
				ReceivedBytes: 96 << 20,
				DialsOK:       14,
				DialsFailed:   1,
			},
		},
	}
}

func sampleTopKSnapshot() topk.TopKSnapshot {
	return topk.TopKSnapshot{
		WindowSeconds:       300.0,
		RollingUniqueKeys:   4200,
		TotalOps:            15000,
		TotalReads:          10000,
		TotalWrites:         5000,
		TotalErrors:         25,
		TotalReadBytes:      50 << 20,
		TotalWriteBytes:     120 << 20,
		EstRPS:              50.0,
		EstWriteBytesPerSec: float64(120<<20) / 300.0,
		EstReadBytesPerSec:  float64(50<<20) / 300.0,
		EstErrorRPS:         25.0 / 300.0,
		MaxPayloadBytes:     2 << 20,
		PayloadBytesBins: [16]int64{
			1: 1200,
			4: 800,
			9: 42,
		},
		TopTenantsByOps: []topk.TenantTrafficEntry{{
			Tenant:              "tenant-alpha",
			ShardKind:           "kv",
			EstOps:              12000,
			EstReads:            9000,
			EstWrites:           3000,
			EstErrors:           5,
			EstReadBytes:        40 << 20,
			EstWriteBytes:       100 << 20,
			MaxPayloadBytes:     2 << 20,
			EstRPS:              40.0,
			EstWriteBytesPerSec: float64(100<<20) / 300.0,
			EstReadBytesPerSec:  float64(40<<20) / 300.0,
		}},
		TopTenantsByWriteBytes: []topk.TenantTrafficEntry{{
			Tenant:              "tenant-alpha",
			ShardKind:           "kv",
			EstOps:              12000,
			EstWrites:           3000,
			EstWriteBytes:       100 << 20,
			MaxPayloadBytes:     2 << 20,
			EstWriteBytesPerSec: float64(100<<20) / 300.0,
		}},
		TopTenantsByReadBytes: []topk.TenantTrafficEntry{{
			Tenant:             "tenant-alpha",
			ShardKind:          "kv",
			EstOps:             12000,
			EstReads:           9000,
			EstReadBytes:       40 << 20,
			EstReadBytesPerSec: float64(40<<20) / 300.0,
		}},
		TopTenantsByErrors: []topk.TenantTrafficEntry{{
			Tenant:        "tenant-alpha",
			ShardKind:     "kv",
			EstOps:        12000,
			EstErrors:     5,
			EstErrorRPS:   5.0 / 300.0,
			LastErrReason: "overlay_full",
		}},
		TopHotKeys: []topk.HotKeyEntry{{
			Tenant:        "tenant-alpha",
			Namespace:     "sessions",
			Key:           "user:42",
			ShardKind:     "kv",
			EstOps:        6000,
			EstErrors:     2,
			EstReadBytes:  20 << 20,
			EstWriteBytes: 10 << 20,
			EstRPS:        20.0,
		}},
	}
}

func TestFormatHelpers(t *testing.T) {
	require.Equal(t, "0 B", admin.FormatBytes(0))
	require.Equal(t, "512 B", admin.FormatBytes(512))
	require.Equal(t, "1.0 KiB", admin.FormatBytes(1024))
	require.Equal(t, "2.50 MiB", admin.FormatBytes(2*1024*1024+512*1024))
	require.Equal(t, "1.50 GiB", admin.FormatBytes(1536<<20))
	require.Equal(t, "-1.0 KiB", admin.FormatBytes(-1024))

	require.Equal(t, "512 B/s", admin.FormatBytesPerSec(512))
	require.Equal(t, "2.0 KiB/s", admin.FormatBytesPerSec(2048))
	require.Equal(t, "1.00 MiB/s", admin.FormatBytesPerSec(1<<20))
	require.Equal(t, "1.00 GiB/s", admin.FormatBytesPerSec(1<<30))

	require.Equal(t, "0.50/s", admin.FormatRate(0.5))
	require.Equal(t, "42.5/s", admin.FormatRate(42.5))
	require.Equal(t, "2.5k/s", admin.FormatRate(2500))
}

func TestRenderAllFunctionsTextAndJSON(t *testing.T) {
	stResp := sampleStatusResponse()
	tbl := sampleTable()
	snap := sampleTopKSnapshot()

	shardDebug := cluster.ShardDebug{
		ShardID:         3,
		Kind:            "kv",
		Mode:            "primary",
		Role:            "primary",
		Open:            true,
		Term:            4,
		Epoch:           2,
		Primary:         "n1",
		Replicas:        []string{"n1", "n2", "n3"},
		InSync:          []string{"n1", "n2"},
		Expanding:       []string{"n3"},
		DurableLSN:      1000,
		CommittedLSN:    1000,
		AppliedLSN:      997,
		ApplyLagLSN:     3,
		TailBytes:       4 << 20,
		TailRecords:     250,
		KVOverlayBytes:  12 << 20,
		KVOverlayBudget: 64 << 20,
		Peers: []cluster.PeerReplDebug{
			{NodeID: "n2", InSync: true, AckedLSN: 1000, AppliedLSN: 999, LagLSN: 0, AckP99US: 420},
			{NodeID: "n3", Expanding: true, AckedLSN: 980, AppliedLSN: 975, LagLSN: 20, ConsecutiveErrs: 1},
		},
		TopKSummary: &snap,
	}

	clusterStatus := admin.ClusterStatusResult{
		Seed:         "10.0.0.1:7000",
		TableVersion: 12,
		Table:        tbl,
		RaftLeader:   "n1",
		RaftTerm:     5,
		RaftMembers:  stResp.RaftMembers,
		Nodes: []admin.NodeStatusView{
			{NodeID: "n1", Addr: "10.0.0.1:7000", Status: &stResp},
			{NodeID: "n2", Addr: "10.0.0.2:7000", Error: "connection refused"},
		},
		NodeErrors: map[string]string{"n2": "connection refused"},
	}

	raftResp := admin.RaftDebugResponse{
		NodeID:     "n1",
		Configured: true,
		Leader:     "n1",
		Members:    stResp.RaftMembers,
		RaftStats: raftcoord.RaftStats{
			NodeID:          "n1",
			State:           "Leader",
			Term:            5,
			LastLogIndex:    42,
			LastLogTerm:     5,
			CommitIndex:     42,
			AppliedIndex:    42,
			FSMTableVersion: 12,
			LeaderID:        "n1",
			LeaderAddr:      "10.0.0.1:7000",
			Voters:          2,
			NonVoters:       1,
			Stats:           map[string]string{"state": "Leader", "term": "5"},
		},
	}

	reportsResp := admin.ReportsDebugResponse{
		NodeID:     "n1",
		Configured: true,
		Reports: raftcoord.ReportsDebug{
			NodeID:           "n1",
			LeaderID:         "n1",
			LeaderAddr:       "10.0.0.1:7000",
			IsLeader:         true,
			LeaderForMS:      15000,
			GraceRemainingMS: 0,
			LeaseTTLMS:       5000,
			MaxDriftMS:       500,
			TableVersion:     12,
			Nodes: []raftcoord.NodeReportDebug{
				{
					NodeID:           "n1",
					BootID:           "n1-boot-abcdef",
					Reported:         true,
					AgeMS:            45,
					LeaseRemainingMS: 4955,
					Alive:            true,
					InRaft:           true,
					Voter:            true,
					DiskFreeBytes:    80 << 30,
					DiskTotalBytes:   100 << 30,
					ShardCount:       3,
				},
			},
		},
		Discovery: &raftcoord.DiscoveryDebug{
			Configured: true,
			Seeds:      []string{"10.0.0.1:7000", "10.0.0.2:7000"},
			Replies: []raftcoord.SeedReply{{
				Addr: "10.0.0.1:7000",
				Reply: raftcoord.DiscoverReply{
					ID:        "n1",
					RaftAddr:  "10.0.0.1:7001",
					InCluster: true,
					Leader:    "n1",
				},
			}},
		},
	}

	shardResp := admin.ShardDebugResponse{
		NodeID: "n1",
		Found:  true,
		Shard:  shardDebug,
	}

	shardsRes := admin.ClusterShardsResult{
		Nodes:        2,
		TableVersion: 12,
		ClusterWide:  true,
		NodeErrors:   map[string]string{"n3": "timeout"},
		Shards: []admin.NodeShardDebug{
			{NodeID: "n1", Addr: "10.0.0.1:7000", Shard: shardDebug},
		},
	}

	readyResp := admin.ReadyResponse{
		NodeID: "n1",
		Ready:  false,
		Reason: "primary shard 3 is not open",
		Details: map[string]any{
			"table_version":  uint64(12),
			"open_primaries": 1,
		},
		Status: stResp.Status,
	}

	topKRes := admin.ClusterTopKResult{
		Nodes:          2,
		ShardsIncluded: 4,
		NodeErrors:     map[string]string{"n3": "dial failed"},
		Snapshot:       snap,
	}

	tenantRes := admin.ClusterTenantResult{
		Tenant:         "tenant-alpha",
		Nodes:          2,
		ShardsIncluded: 4,
		NodeErrors:     map[string]string{"n3": "dial failed"},
		Summary:        admin.BuildTenantSummary("tenant-alpha", snap),
		Snapshot:       snap,
	}

	cases := []struct {
		name     string
		render   func(w *bytes.Buffer, asJSON bool) error
		contains []string
	}{
		{
			name:   "RenderStatus",
			render: func(w *bytes.Buffer, asJSON bool) error { return admin.RenderStatus(w, stResp, asJSON) },
			contains: []string{
				"node:", "n1", "64.00 MiB", "12.00 MiB", "128.00 MiB",
			},
		},
		{
			name:   "RenderClusterStatus",
			render: func(w *bytes.Buffer, asJSON bool) error { return admin.RenderClusterStatus(w, clusterStatus, asJSON) },
			contains: []string{
				"NODE", "SHARD", "n1", "n2", "connection refused", "node errors:",
			},
		},
		{
			name:   "RenderRaft",
			render: func(w *bytes.Buffer, asJSON bool) error { return admin.RenderRaft(w, raftResp, asJSON) },
			contains: []string{
				"Leader", "MEMBER", "SUFFRAGE", "STAT", "n1",
			},
		},
		{
			name:   "RenderReports",
			render: func(w *bytes.Buffer, asJSON bool) error { return admin.RenderReports(w, reportsResp, asJSON) },
			contains: []string{
				"Raft leader", "NODE", "ALIVE", "discovery:", "IN CLUSTER",
			},
		},
		{
			name:   "RenderShard",
			render: func(w *bytes.Buffer, asJSON bool) error { return admin.RenderShard(w, shardResp, asJSON) },
			contains: []string{
				"shard:", "primary", "4.00 MiB", "12.00 MiB", "PEER", "420us",
			},
		},
		{
			name:   "RenderShards",
			render: func(w *bytes.Buffer, asJSON bool) error { return admin.RenderShards(w, shardsRes, asJSON) },
			contains: []string{
				"SHARD", "KIND", "KV OVERLAY", "n1", "node errors:",
			},
		},
		{
			name:   "RenderTable",
			render: func(w *bytes.Buffer, asJSON bool) error { return admin.RenderTable(w, tbl, asJSON) },
			contains: []string{
				"version:", "NODE", "SHARD", "n1", "drain", "degraded",
			},
		},
		{
			name:   "RenderReady",
			render: func(w *bytes.Buffer, asJSON bool) error { return admin.RenderReady(w, readyResp, asJSON) },
			contains: []string{
				"n1 is not ready", "primary shard 3 is not open", "DETAIL", "table_version",
			},
		},
		{
			name:   "RenderTopK",
			render: func(w *bytes.Buffer, asJSON bool) error { return admin.RenderTopK(w, topKRes, asJSON) },
			contains: []string{
				"rolling unique keys:", "payload size histogram:", "top tenants (by ops):",
				"top tenants (by write bytes):", "top tenants (by read bytes):",
				"top tenants (by errors):", "top hot keys:", "tenant-alpha", "overlay_full", "user:42",
			},
		},
		{
			name:   "RenderTenant",
			render: func(w *bytes.Buffer, asJSON bool) error { return admin.RenderTenant(w, tenantRes, asJSON) },
			contains: []string{
				"tenant:", "tenant-alpha", "100.00 MiB", "40.00 MiB",
				"by shard kind:", "shard payload size histogram (all tenants):", "top hot keys:", "user:42",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var textBuf bytes.Buffer
			require.NoError(t, tc.render(&textBuf, false))
			textOut := textBuf.String()
			require.NotEmpty(t, textOut)
			for _, sub := range tc.contains {
				require.Contains(t, textOut, sub)
			}

			var jsonBuf bytes.Buffer
			require.NoError(t, tc.render(&jsonBuf, true))
			require.True(t, json.Valid(jsonBuf.Bytes()), "invalid JSON output:\n%s", jsonBuf.String())
		})
	}

	// Verify nil table renders cleanly without panicking.
	var nilBuf bytes.Buffer
	require.NoError(t, admin.RenderTable(&nilBuf, nil, false))
	require.Contains(t, nilBuf.String(), "<nil>")
}

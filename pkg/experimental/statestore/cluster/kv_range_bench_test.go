package cluster_test

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

func newBench2NodeKVTCPCluster(b *testing.B) *benchTCPCluster {
	b.Helper()

	clk := sys.NewRealClock()
	coord := cluster.NewMemCoordinator(clk)

	nodeIDs := []string{"kv-bench-n1", "kv-bench-n2"}
	azs := []string{"az-a", "az-b"}

	transports := make(map[string]*tcp.Transport, len(nodeIDs))
	addrs := make(map[string]string, len(nodeIDs))
	nodes := make(map[string]*cluster.Node, len(nodeIDs))

	var handlerMu sync.RWMutex
	handlers := make(map[string]cluster.Handler, len(nodeIDs))

	for _, id := range nodeIDs {
		tr := tcp.New(tcp.Config{
			ControlStreamsPerNode: 4,
			BulkStreamsPerNode:    2,
		})
		nodeID := id
		addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			handlerMu.RLock()
			h := handlers[nodeID]
			handlerMu.RUnlock()
			if h == nil {
				return 0, nil, cluster.ErrPeerUnavailable
			}
			return h(ctx, msgID, payload)
		})
		if err != nil {
			b.Fatalf("tcp listen %s: %v", id, err)
		}
		transports[id] = tr
		addrs[id] = addr
	}

	initNodes := make([]cluster.NodeRow, len(nodeIDs))
	for i, id := range nodeIDs {
		initNodes[i] = cluster.NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[i],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	if _, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        initNodes,
		RF:           2,
		NumRunShards: 1,
		NumKVShards:  2,
	}); err != nil {
		cancel()
		b.Fatalf("CmdInit: %v", err)
	}

	for i, id := range nodeIDs {
		node, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:         id,
			Addr:           addrs[id],
			AZ:             azs[i],
			BootID:         id + "-boot-1",
			DataDir:        b.TempDir(),
			Clock:          clk,
			Coordinator:    coord,
			Transport:      transports[id],
			ReportInterval: 200 * time.Millisecond,
			KeyTTL:         24 * time.Hour,
			ClaimTTL:       24 * time.Hour,
		})
		if err != nil {
			cancel()
			b.Fatalf("NewNode %s: %v", id, err)
		}
		nodes[id] = node
		handlerMu.Lock()
		handlers[id] = node.HandleRPC
		handlerMu.Unlock()
	}

	for _, id := range nodeIDs {
		if err := nodes[id].Start(ctx); err != nil {
			cancel()
			b.Fatalf("Start %s: %v", id, err)
		}
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		ready := true
		tbl := coord.Table()
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				ready = false
				break
			}
			rep := nodes[sr.Primary].Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				ready = false
				break
			}
			for _, peer := range sr.InSync {
				if peer == sr.Primary {
					continue
				}
				if nodes[peer].Replica(sr.ShardID) == nil {
					ready = false
					break
				}
				if r := rep.Replicator(); r == nil || r.PeerAckedLSN(peer) < 1 {
					ready = false
					break
				}
			}
			if !ready {
				break
			}
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			b.Fatalf("timed out waiting for 2-node KV TCP benchmark cluster to open")
		}
		time.Sleep(5 * time.Millisecond)
	}

	clientTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 4,
		BulkStreamsPerNode:    2,
	})
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    clientTr,
		Seeds:        []string{addrs["kv-bench-n1"], addrs["kv-bench-n2"]},
		Clock:        clk,
		MaxRetries:   5,
		RetryBackoff: 10 * time.Millisecond,
	})
	if err != nil {
		cancel()
		b.Fatalf("NewClient: %v", err)
	}
	if _, err := client.RefreshTable(ctx); err != nil {
		cancel()
		b.Fatalf("RefreshTable: %v", err)
	}

	bc := &benchTCPCluster{
		b:          b,
		coord:      coord,
		nodes:      nodes,
		nodeOrder:  nodeIDs,
		transports: transports,
		clientTr:   clientTr,
		client:     client,
		cancel:     cancel,
	}
	b.Cleanup(bc.close)
	return bc
}

// BenchmarkClusterKVRange measures end-to-end Client.KVRange over TCP on a
// 2-node RF=2 KV cluster (Pebble + WAL + wire codec) across KeysOnly, value
// payloads, forward/reverse order, and prefix filtering.
func BenchmarkClusterKVRange(b *testing.B) {
	bc := newBench2NodeKVTCPCluster(b)
	ctx := context.Background()

	var tenant [32]byte
	copy(tenant[:], "bench-kv-range-tenant")
	const (
		ns  = "items"
		dir = "vol:bench"
	)

	val512 := bytes.Repeat([]byte("a"), 512)
	val4K := bytes.Repeat([]byte("b"), 4096)
	for i := range 200 {
		prefix := "small:"
		val := val512
		if i >= 100 {
			prefix = "large:"
			val = val4K
		}
		k, err := kvstore.NewDirKey(tenant, kvstore.KindValue, ns, dir, fmt.Sprintf("%s%04d", prefix, i%100))
		if err != nil {
			b.Fatalf("NewDirKey: %v", err)
		}
		if _, err := bc.client.KVSet(ctx, kvstore.SetReq{
			Key:   k,
			Value: val,
			TTL:   time.Hour,
		}); err != nil {
			b.Fatalf("seed KVSet(%d): %v", i, err)
		}
	}

	// Wait for seeded writes to drain from the overlay into Pebble so all
	// sub-benchmarks measure steady-state engine reads consistently.
	routeKey, err := kvstore.DirRouteKey(tenant, kvstore.KindValue, ns, dir)
	if err != nil {
		b.Fatalf("DirRouteKey: %v", err)
	}
	sr, ok := bc.coord.Table().RouteKVKey(routeKey)
	if !ok {
		b.Fatalf("RouteKVKey: shard not found")
	}
	drainDeadline := time.Now().Add(10 * time.Second)
	for {
		kv := bc.nodes[sr.Primary].KVShard(sr.ShardID)
		if kv != nil && kv.CommittedLSN() > 0 && kv.AppliedLSN() >= kv.CommittedLSN() {
			if tbl := kv.Table(); tbl != nil && tbl.OverlayBytes() == 0 {
				break
			}
		}
		if time.Now().After(drainDeadline) {
			b.Fatalf("timed out waiting for seeded KV writes to drain into Pebble")
		}
		time.Sleep(5 * time.Millisecond)
	}

	cases := []struct {
		name     string
		prefix   string
		limit    int
		keysOnly bool
		reverse  bool
	}{
		{"KeysOnly/Forward/50", "small:", 50, true, false},
		{"KeysOnly/Reverse/50", "small:", 50, true, true},
		{"Values512B/Forward/50", "small:", 50, false, false},
		{"Values512B/Reverse/50", "small:", 50, false, true},
		{"Values4KiB/Forward/50", "large:", 50, false, false},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			req := kvstore.RangeReq{
				Tenant:    tenant,
				Kind:      kvstore.KindValue,
				Namespace: ns,
				Directory: dir,
				Prefix:    tc.prefix,
				Limit:     tc.limit,
				KeysOnly:  tc.keysOnly,
				Reverse:   tc.reverse,
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				resp, err := bc.client.KVRange(ctx, req)
				if err != nil || len(resp.Entries) != tc.limit {
					b.Fatalf("KVRange: len=%d err=%v", len(resp.Entries), err)
				}
			}
		})
	}
}

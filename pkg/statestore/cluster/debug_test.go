package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/topk"
	"github.com/oklog/ulid/v2"
)

func TestNodeTopKHeavyHittersAndMerge(t *testing.T) {
	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	tr := NewMemTransport(clk)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Single-node cluster hosting 1 Run shard, 1 Idem shard, and 4 KV shards so
	// Node.TopK(..., -1) exercises multi-shard merging directly on one node.
	if _, err := coord.Propose(ctx, Command{
		Type:          CmdInit,
		RF:            1,
		NumRunShards:  1,
		NumIdemShards: 1,
		NumKVShards:   4,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "addr-n1", AZ: "az-a", BootID: "n1-b1", Voter: true},
		},
	}); err != nil {
		t.Fatalf("CmdInit: %v", err)
	}

	node, err := NewNode(NodeConfig{
		NodeID:         "n1",
		Addr:           "addr-n1",
		AZ:             "az-a",
		BootID:         "n1-b1",
		Voter:          true,
		DataDir:        t.TempDir(),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      tr.Client("addr-n1"),
		ReportInterval: 40 * time.Millisecond,
		KeyTTL:         time.Hour,
		ClaimTTL:       time.Minute,
		EngineOpts:     testSmallEngineOpts(),
		KVUseMemEngine: true,
		KVOverlayBytes: 32 << 20,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	tr.Register("addr-n1", node.HandleRPC)
	t.Cleanup(func() { _ = node.Close() })

	if err := node.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		tbl := coord.Table()
		ready := true
		for _, sr := range tbl.Shards {
			rep := node.Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				ready = false
				break
			}
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("shards did not open")
		}
		time.Sleep(10 * time.Millisecond)
	}

	client, err := NewClient(ClientConfig{
		Transport:   tr,
		Coordinator: coord,
		Clock:       clk,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Find two keys for tenant-big-writer that land on distinct KV shards so we
	// prove multi-shard TopK merging sums byte totals across shards.
	tbl := coord.Table()
	var bigKey1, bigKey2 kvstore.Key
	var shard1, shard2 uint32
	for i := range 2000 {
		k := makeTestTenantKey(kvstore.KindValue, "tenant-big-writer", "blobs", fmt.Sprintf("obj-%d", i))
		sr, ok := tbl.RouteKVKey(k)
		if !ok {
			continue
		}
		if shard1 == 0 {
			bigKey1 = k
			shard1 = sr.ShardID
		} else if sr.ShardID != shard1 {
			bigKey2 = k
			shard2 = sr.ShardID
			break
		}
	}
	if shard1 == 0 || shard2 == 0 {
		t.Fatalf("could not find keys on two distinct KV shards")
	}

	// 1. tenant-big-writer: 2 writes of 512 KiB across 2 shards (1 MiB total written).
	payload512K := bytes.Repeat([]byte("W"), 512<<10)
	if _, err := client.KVSet(ctx, kvstore.SetReq{Key: bigKey1, Value: payload512K, TTL: time.Hour}); err != nil {
		t.Fatalf("KVSet big1: %v", err)
	}
	if _, err := client.KVSet(ctx, kvstore.SetReq{Key: bigKey2, Value: payload512K, TTL: time.Hour}); err != nil {
		t.Fatalf("KVSet big2: %v", err)
	}

	// 2. tenant-hot-reader: 1 write of 512B + 40 reads of 512B on a single hot key.
	hotKey := makeTestTenantKey(kvstore.KindValue, "tenant-hot-reader", "cache", "hot-item")
	payload512B := bytes.Repeat([]byte("R"), 512)
	if _, err := client.KVSet(ctx, kvstore.SetReq{Key: hotKey, Value: payload512B, TTL: time.Hour}); err != nil {
		t.Fatalf("KVSet hot: %v", err)
	}
	for range 40 {
		if _, val, err := client.KVGet(ctx, hotKey); err != nil || len(val) != 512 {
			t.Fatalf("KVGet hot: len=%d err=%v", len(val), err)
		}
	}

	// 3. tenant-errors: 10 failed CAS updates (ErrConflict).
	errKey := makeTestTenantKey(kvstore.KindValue, "tenant-errors", "locks", "contended")
	wrongVer := uint64(99)
	for range 10 {
		_, err := client.KVSet(ctx, kvstore.SetReq{
			Key:      errKey,
			Value:    []byte("v"),
			Expected: &wrongVer,
			TTL:      time.Hour,
		})
		if !errors.Is(err, kvstore.ErrConflict) {
			t.Fatalf("expected ErrConflict, got %v", err)
		}
	}

	// 4. Run + Idem traffic.
	runID := ulid.Make()
	if _, err := client.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:   runID,
		Meta: statestore.RecordMeta{ID: runID, Body: []byte(`{"ok":true}`)},
		Keys: statestore.RecordKeys{
			GlobalKey: &statestore.GlobalKeyRef{Namespace: "acct-run-idem", Key: "idem-k1"},
		},
	}); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}

	// Query merged KV TopK across all 4 KV shards.
	kvSnap, kvCount, err := node.TopK(topk.TopKOptions{TopN: 10, ShardKind: "kv"}, -1)
	if err != nil {
		t.Fatalf("TopK(kv): %v", err)
	}
	if kvCount != 4 {
		t.Fatalf("expected 4 KV shards sampled, got %d", kvCount)
	}
	if len(kvSnap.TopTenantsByOps) == 0 || kvSnap.TopTenantsByOps[0].Tenant != "tenant-hot-reader" {
		t.Fatalf("expected tenant-hot-reader #1 by ops, got %+v", kvSnap.TopTenantsByOps)
	}
	if kvSnap.TopTenantsByOps[0].EstOps < 41 {
		t.Fatalf("expected tenant-hot-reader EstOps >= 41, got %d", kvSnap.TopTenantsByOps[0].EstOps)
	}
	if len(kvSnap.TopTenantsByWriteBytes) == 0 || kvSnap.TopTenantsByWriteBytes[0].Tenant != "tenant-big-writer" {
		t.Fatalf("expected tenant-big-writer #1 by write bytes, got %+v", kvSnap.TopTenantsByWriteBytes)
	}
	if kvSnap.TopTenantsByWriteBytes[0].EstWriteBytes < 1<<20 {
		t.Fatalf("expected merged write bytes >= 1 MiB across 2 shards, got %d", kvSnap.TopTenantsByWriteBytes[0].EstWriteBytes)
	}
	if len(kvSnap.TopTenantsByReadBytes) == 0 || kvSnap.TopTenantsByReadBytes[0].Tenant != "tenant-hot-reader" {
		t.Fatalf("expected tenant-hot-reader #1 by read bytes, got %+v", kvSnap.TopTenantsByReadBytes)
	}
	if kvSnap.TopTenantsByReadBytes[0].EstReadBytes < 40*512 {
		t.Fatalf("expected tenant-hot-reader read bytes >= %d, got %d", 40*512, kvSnap.TopTenantsByReadBytes[0].EstReadBytes)
	}
	if len(kvSnap.TopTenantsByErrors) == 0 || kvSnap.TopTenantsByErrors[0].Tenant != "tenant-errors" {
		t.Fatalf("expected tenant-errors #1 by errors, got %+v", kvSnap.TopTenantsByErrors)
	}
	if kvSnap.TopTenantsByErrors[0].EstErrors < 10 || kvSnap.TopTenantsByErrors[0].LastErrReason != "conflict" {
		t.Fatalf("unexpected error entry: %+v", kvSnap.TopTenantsByErrors[0])
	}
	if len(kvSnap.TopHotKeys) == 0 || kvSnap.TopHotKeys[0].Key != "hot-item" || kvSnap.TopHotKeys[0].Namespace != "cache" {
		t.Fatalf("expected hot-item #1 hot key, got %+v", kvSnap.TopHotKeys)
	}

	// Single-shard query on shard1 should only see half (512 KiB) of tenant-big-writer's writes.
	singleSnap, singleCount, err := node.TopK(topk.TopKOptions{TopN: 10, Tenant: "tenant-big-writer"}, int(shard1))
	if err != nil {
		t.Fatalf("TopK(shard %d): %v", shard1, err)
	}
	if singleCount != 1 {
		t.Fatalf("expected singleCount=1, got %d", singleCount)
	}
	if len(singleSnap.TopTenantsByWriteBytes) != 1 || singleSnap.TopTenantsByWriteBytes[0].EstWriteBytes != 512<<10 {
		t.Fatalf("expected 512 KiB on shard1, got %+v", singleSnap.TopTenantsByWriteBytes)
	}

	// All-shard query includes Run and Idem traffic as well.
	allSnap, allCount, err := node.TopK(topk.TopKOptions{TopN: 20, Tenant: "acct-run-idem"}, -1)
	if err != nil {
		t.Fatalf("TopK(all): %v", err)
	}
	if allCount != 6 {
		t.Fatalf("expected 6 shards sampled (1 run + 1 idem + 4 kv), got %d", allCount)
	}
	if len(allSnap.TopTenantsByOps) < 2 {
		t.Fatalf("expected acct-run-idem entries for both run and idem shards, got %+v", allSnap.TopTenantsByOps)
	}

	// Unmounted shard ID returns ErrShardNotFound.
	if _, _, err := node.TopK(topk.TopKOptions{}, 99999); !errors.Is(err, ErrShardNotFound) {
		t.Fatalf("expected ErrShardNotFound for unmounted shard, got %v", err)
	}
}

func TestNodeDebugStatusShardsAndAdminHandler(t *testing.T) {
	c := newMetricsTCPCluster(t, 1, 1, 2, 16<<20)
	ctx := context.Background()

	// Drive one KV write so tail, WAL, transport, and TopK summaries are populated.
	k := makeTestTenantKey(kvstore.KindValue, "tenant-debug", "ns", "k-debug")
	if _, err := c.client.KVSet(ctx, kvstore.SetReq{
		Key:   k,
		Value: []byte("hello-debug"),
		TTL:   time.Hour,
	}); err != nil {
		t.Fatalf("KVSet: %v", err)
	}

	n1 := c.nodes["n1"]
	if n1.Transport() != c.transports["n1"] {
		t.Fatalf("Transport() accessor mismatch")
	}

	// 1. Node.Status()
	status := n1.Status()
	if status.NodeID != "n1" || status.AZ != "az-a" || status.BootID != "n1-boot-1" || !status.Voter || status.Closed {
		t.Fatalf("unexpected NodeStatus identity fields: %+v", status)
	}
	if status.TableVersion < 1 || status.TotalShards != 4 || status.MountedShards != 4 {
		t.Fatalf("unexpected shard counts in NodeStatus: %+v", status)
	}
	if status.OpenPrimaries != status.PrimariesByKind["run"]+status.PrimariesByKind["idem"]+status.PrimariesByKind["kv"] {
		t.Fatalf("expected all primary shards open: %+v", status)
	}
	if status.WAL.ActiveSegments < 1 || status.WAL.CurrentDiskBytes <= 0 {
		t.Fatalf("expected non-empty WAL stats: %+v", status.WAL)
	}
	if status.KV.MountedShards != 2 || status.KV.OverlayBudgetBytes <= 0 {
		t.Fatalf("expected KV stats populated: %+v", status.KV)
	}
	if status.Transport == nil || status.Transport.Connections <= 0 {
		t.Fatalf("expected TCP TransportMetricsSnapshot populated, got %+v", status.Transport)
	}
	if _, err := json.Marshal(status); err != nil {
		t.Fatalf("json.Marshal(NodeStatus): %v", err)
	}

	// 2. Node.AllShardsDebug() & Node.ShardDebug(id)
	allShards := n1.AllShardsDebug()
	if len(allShards) != 4 {
		t.Fatalf("expected 4 shards in AllShardsDebug, got %d", len(allShards))
	}
	for i := 1; i < len(allShards); i++ {
		if allShards[i].ShardID <= allShards[i-1].ShardID {
			t.Fatalf("AllShardsDebug not strictly sorted: %+v", allShards)
		}
	}

	kvSR, ok := c.coord.Table().RouteKVKey(k)
	if !ok {
		t.Fatalf("RouteKVKey failed")
	}
	primaryNode := c.nodes[kvSR.Primary]
	sd, found := primaryNode.ShardDebug(kvSR.ShardID)
	if !found {
		t.Fatalf("ShardDebug(%d) not found on primary %s", kvSR.ShardID, kvSR.Primary)
	}
	if sd.Kind != "kv" || sd.Mode != "primary" || sd.Role != "primary" || !sd.Open || sd.Fenced {
		t.Fatalf("unexpected primary ShardDebug: %+v", sd)
	}
	if sd.KVOverlayBudget <= 0 || sd.TailRecords == 0 || sd.TailBytes == 0 {
		t.Fatalf("expected KV overlay budget and non-empty tail: %+v", sd)
	}
	if len(sd.Peers) != 1 || !sd.Peers[0].InSync {
		t.Fatalf("expected 1 in-sync peer in ShardDebug.Peers, got %+v", sd.Peers)
	}
	if sd.TopKSummary == nil || sd.TopKSummary.TotalOps == 0 {
		t.Fatalf("expected non-empty TopKSummary on primary shard after KVSet")
	}
	if _, err := json.Marshal(sd); err != nil {
		t.Fatalf("json.Marshal(ShardDebug): %v", err)
	}

	if _, ok := primaryNode.ShardDebug(99999); ok {
		t.Fatalf("expected ShardDebug(99999) to return false")
	}

	// 3. Node.SetAdminDebugHandler dispatch for MsgAdminStatus..MsgAdminDebugTenant
	debugMsgIDs := []uint8{
		MsgAdminStatus,
		MsgAdminDebugRaft,
		MsgAdminDebugReports,
		MsgAdminDebugShard,
		MsgAdminDebugShards,
		MsgAdminDebugReady,
		MsgAdminDebugTopK,
		MsgAdminDebugTenant,
	}

	// Unregistered handler returns clean ErrInvalidMessage wire error.
	for _, msgID := range debugMsgIDs {
		respID, respBytes, err := n1.HandleRPC(ctx, msgID, nil)
		if err != nil {
			t.Fatalf("HandleRPC(%d) unregistered returned transport err: %v", msgID, err)
		}
		if respID != msgID {
			t.Fatalf("HandleRPC(%d) respID=%d", msgID, respID)
		}
		if wErr := DecodeErrorResp(respBytes); !errors.Is(wErr, ErrInvalidMessage) {
			t.Fatalf("HandleRPC(%d) expected ErrInvalidMessage, got %v", msgID, wErr)
		}
	}

	// Registered handler receives every debug message ID cleanly, even concurrently.
	n1.SetAdminDebugHandler(func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		return msgID, append([]byte(fmt.Sprintf("ok:%d:", msgID)), payload...), nil
	})
	var wg sync.WaitGroup
	for _, id := range debugMsgIDs {
		msgID := id
		wg.Add(1)
		go func() {
			defer wg.Done()
			respID, respBytes, err := n1.HandleRPC(ctx, msgID, []byte("ping"))
			if err != nil {
				t.Errorf("HandleRPC(%d) err: %v", msgID, err)
				return
			}
			want := fmt.Sprintf("ok:%d:ping", msgID)
			if respID != msgID || string(respBytes) != want {
				t.Errorf("HandleRPC(%d) got (%d, %q), want (%d, %q)", msgID, respID, string(respBytes), msgID, want)
			}
		}()
	}
	wg.Wait()

	// Clearing handler with nil restores unregistered error behavior.
	n1.SetAdminDebugHandler(nil)
	_, respBytes, err := n1.HandleRPC(ctx, MsgAdminStatus, nil)
	if err != nil {
		t.Fatalf("HandleRPC after clear: %v", err)
	}
	if wErr := DecodeErrorResp(respBytes); !errors.Is(wErr, ErrInvalidMessage) {
		t.Fatalf("expected ErrInvalidMessage after clearing handler, got %v", wErr)
	}
}

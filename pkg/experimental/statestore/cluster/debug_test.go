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

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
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
		TopKSampleRate: 1,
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
	if _, err := client.CreateRecord(ctx, record.CreateRecordReq{
		ID:   runID,
		Meta: record.RecordMeta{ID: runID, Body: []byte(`{"ok":true}`)},
		Keys: record.RecordKeys{
			GlobalKey: &record.GlobalKeyRef{Namespace: "acct-run-idem", Key: "idem-k1"},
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

func TestNodeTopKPrimariesOnlyAndAllShardsDebugLite(t *testing.T) {
	// 2-node cluster with 1 KV shard (RF=2): exactly one node hosts the open KV
	// primary and the other hosts only the KV follower (0 open KV primaries).
	c := newMetricsTCPCluster(t, 1, 0, 1, 16<<20)
	ctx := context.Background()

	k := makeTestTenantKey(kvstore.KindValue, "tenant-primaries-only", "ns", "k1")
	for range 32 {
		if _, err := c.client.KVSet(ctx, kvstore.SetReq{
			Key:   k,
			Value: []byte("payload"),
			TTL:   time.Hour,
		}); err != nil {
			t.Fatalf("KVSet: %v", err)
		}
	}

	kvSR, ok := c.coord.Table().RouteKVKey(k)
	if !ok {
		t.Fatalf("RouteKVKey failed")
	}
	primaryNode := c.nodes[kvSR.Primary]
	followerID := "n2"
	if kvSR.Primary == "n2" {
		followerID = "n1"
	}
	followerNode := c.nodes[followerID]

	// On the follower node (0 open KV primaries), primariesOnly=true must return
	// an empty snapshot with shardsIncluded=0 instead of falling back to the follower.
	snapPrimOnly, countPrimOnly, err := followerNode.TopKWithMode(topk.TopKOptions{TopN: 10, ShardKind: "kv"}, -1, true)
	if err != nil {
		t.Fatalf("follower TopKWithMode(primariesOnly=true): %v", err)
	}
	if countPrimOnly != 0 || snapPrimOnly.TotalOps != 0 {
		t.Fatalf("expected (empty, 0) on follower with primariesOnly=true, got count=%d totalOps=%d", countPrimOnly, snapPrimOnly.TotalOps)
	}

	// Without primariesOnly, querying the follower falls back to its mounted KV shard.
	_, countFallback, err := followerNode.TopKWithMode(topk.TopKOptions{TopN: 10, ShardKind: "kv"}, -1, false)
	if err != nil {
		t.Fatalf("follower TopKWithMode(primariesOnly=false): %v", err)
	}
	if countFallback != 1 {
		t.Fatalf("expected fallback count=1 on follower with primariesOnly=false, got %d", countFallback)
	}

	// On the primary node, primariesOnly=true returns the primary shard's traffic.
	snapPrimary, countPrimary, err := primaryNode.TopKWithMode(topk.TopKOptions{TopN: 10, ShardKind: "kv"}, -1, true)
	if err != nil {
		t.Fatalf("primary TopKWithMode(primariesOnly=true): %v", err)
	}
	if countPrimary != 1 || snapPrimary.TotalOps == 0 {
		t.Fatalf("expected count=1 and TotalOps>0 on primary, got count=%d totalOps=%d", countPrimary, snapPrimary.TotalOps)
	}

	// AllShardsDebugLite preserves TopKSummary totals while omitting heavy-hitter lists.
	liteShards := primaryNode.AllShardsDebugLite()
	fullShards := primaryNode.AllShardsDebug()
	if len(liteShards) != len(fullShards) {
		t.Fatalf("lite shard count %d != full shard count %d", len(liteShards), len(fullShards))
	}
	var foundLiteKV, foundFullKV bool
	for _, sd := range liteShards {
		if sd.ShardID != kvSR.ShardID {
			continue
		}
		foundLiteKV = true
		if sd.TopKSummary == nil || sd.TopKSummary.TotalOps == 0 {
			t.Fatalf("expected non-empty TopKSummary.TotalOps in AllShardsDebugLite, got %+v", sd.TopKSummary)
		}
		if len(sd.TopKSummary.TopTenantsByOps) != 0 ||
			len(sd.TopKSummary.TopTenantsByWriteBytes) != 0 ||
			len(sd.TopKSummary.TopTenantsByReadBytes) != 0 ||
			len(sd.TopKSummary.TopTenantsByErrors) != 0 ||
			len(sd.TopKSummary.TopHotKeys) != 0 {
			t.Fatalf("expected heavy-hitter lists omitted in AllShardsDebugLite, got %+v", sd.TopKSummary)
		}
	}
	for _, sd := range fullShards {
		if sd.ShardID != kvSR.ShardID {
			continue
		}
		foundFullKV = true
		if sd.TopKSummary == nil || len(sd.TopKSummary.TopTenantsByOps) == 0 {
			t.Fatalf("expected TopTenantsByOps populated in AllShardsDebug, got %+v", sd.TopKSummary)
		}
	}
	if !foundLiteKV || !foundFullKV {
		t.Fatalf("KV shard %d missing from AllShardsDebug results", kvSR.ShardID)
	}
}

func TestNodeRecordTopKOutcomeZeroAllocUnsampled(t *testing.T) {
	if got := (NodeConfig{}).withDefaults().TopKSampleRate; got != 16 {
		t.Fatalf("default TopKSampleRate = %d, want 16", got)
	}

	clk := sys.NewRealClock()
	n := &Node{clock: clk}

	// KV unsampled path: after the first sampled event (seq 0), the next 15
	// non-error outcomes must perform zero allocations and skip formatting.
	kvTracker := topk.NewTracker(topk.TrackerOptions{
		Now:             clk.Now(),
		SampleRate:      16,
		ErrorSampleRate: 1,
	})
	kvMS := &mountedShard{shardID: 1, kind: ShardKindKV, topk: kvTracker}
	kvKey := makeTestTenantKey(kvstore.KindValue, "tenant-zero-alloc", "ns-hot", "key-hot")
	kvOut := kvOutcomeForKey(kvKey)
	kvOut.ms = kvMS
	kvOut.readBytes = 256

	// Event #1 is sampled (seq 0 -> weight 16).
	n.recordTopKOutcome(&kvOut, opKVGet, shardKindIdxKV, statusOK, false)

	// Events #2..#16 (seq 1 warmup + seq 2..15 measured by AllocsPerRun(14))
	// are all unsampled -> must allocate 0 allocs/op.
	kvAllocs := testing.AllocsPerRun(14, func() {
		out := kvOutcomeForKey(kvKey)
		out.ms = kvMS
		out.readBytes = 256
		n.recordTopKOutcome(&out, opKVGet, shardKindIdxKV, statusOK, false)
	})
	if kvAllocs != 0 {
		t.Fatalf("unsampled KV recordTopKOutcome allocs/op = %.2f, want 0", kvAllocs)
	}
	// Verify none of those 15 unsampled events mutated TotalOps (still 16 from seq 0).
	if got := kvTracker.Snapshot(clk.Now().Add(time.Second), topk.TopKOptions{SummaryOnly: true}).TotalOps; got != 16 {
		t.Fatalf("expected TotalOps=16 after 15 unsampled events, got %d", got)
	}

	// Run unsampled path: storing ulid.ULID without eager .String() must also be 0 allocs/op.
	runTracker := topk.NewTracker(topk.TrackerOptions{
		Now:             clk.Now(),
		SampleRate:      16,
		ErrorSampleRate: 1,
	})
	runMS := &mountedShard{shardID: 2, kind: ShardKindRun, topk: runTracker}
	runID := ulid.Make()
	firstRunOut := clientRPCOutcome{
		ms:        runMS,
		shardKind: ShardKindRun,
		namespace: "run",
		runID:     runID,
		hasRunID:  true,
		readBytes: 128,
	}
	n.recordTopKOutcome(&firstRunOut, opLoadSteps, shardKindIdxRun, statusOK, false)

	runAllocs := testing.AllocsPerRun(14, func() {
		out := clientRPCOutcome{
			ms:        runMS,
			shardKind: ShardKindRun,
			namespace: "run",
			runID:     runID,
			hasRunID:  true,
			readBytes: 128,
		}
		n.recordTopKOutcome(&out, opLoadSteps, shardKindIdxRun, statusOK, false)
	})
	if runAllocs != 0 {
		t.Fatalf("unsampled Run recordTopKOutcome allocs/op = %.2f, want 0", runAllocs)
	}

	// Errors are always sampled (1-in-1) and formatted properly.
	errOut := kvOutcomeForKey(kvKey)
	errOut.ms = kvMS
	n.recordTopKOutcome(&errOut, opKVSet, shardKindIdxKV, statusOverlayFull, true)

	kvSnap := kvTracker.Snapshot(clk.Now().Add(time.Second), topk.TopKOptions{TopN: 10})
	if len(kvSnap.TopTenantsByOps) != 1 || kvSnap.TopTenantsByOps[0].Tenant != "tenant-zero-alloc" {
		t.Fatalf("unexpected KV snapshot tenants: %+v", kvSnap.TopTenantsByOps)
	}
	if kvSnap.TotalErrors != 1 || len(kvSnap.TopTenantsByErrors) != 1 || kvSnap.TopTenantsByErrors[0].LastErrReason != "overlay_full" {
		t.Fatalf("expected error always recorded on KV tracker, got %+v", kvSnap.TopTenantsByErrors)
	}

	runSnap := runTracker.Snapshot(clk.Now().Add(time.Second), topk.TopKOptions{TopN: 10})
	if len(runSnap.TopHotKeys) != 1 || runSnap.TopHotKeys[0].Key != runID.String() {
		t.Fatalf("expected Run ULID formatted on sampled event, got %+v", runSnap.TopHotKeys)
	}
}

func TestShardDebugIncludesRunEngineStats(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	emb, err := NewEmbedded(ctx, EmbeddedConfig{
		KeyTTL: time.Hour,
		EngineOpts: []engine.Option{
			engine.WithMaxRuns(64),
			engine.WithNumSprigs(4),
			engine.WithArenaBytes(2 * engine.SlabSize),
		},
	})
	if err != nil {
		t.Fatalf("NewEmbedded: %v", err)
	}
	defer func() { _ = emb.Close() }()

	cli := emb.Client()
	id1 := ulid.Make()
	id2 := ulid.Make()
	for _, id := range []ulid.ULID{id1, id2} {
		req := record.CreateRecordReq{
			ID: id,
			Meta: record.RecordMeta{
				ID:           id,
				AuxVersion:   1,
				StartedAtSet: true,
				StartedAtMS:  time.Now().UnixMilli(),
				Body:         []byte(`{"ok":true}`),
			},
			Events: [][]byte{[]byte(`{"name":"debug/test"}`)},
		}
		if _, err := cli.CreateRecord(ctx, req); err != nil {
			t.Fatalf("CreateRecord(%s): %v", id, err)
		}
	}
	if err := cli.DeleteRecord(ctx, record.DeleteRecordReq{ID: id2}); err != nil {
		t.Fatalf("DeleteRecord(%s): %v", id2, err)
	}

	shards := emb.Node().AllShardsDebug()
	var runSD *ShardDebug
	for i := range shards {
		if shards[i].Kind == ShardKindRun.String() {
			runSD = &shards[i]
			break
		}
	}
	if runSD == nil {
		t.Fatalf("expected Run shard in AllShardsDebug, got %+v", shards)
	}
	if runSD.RunIndexLive != 1 || runSD.RunIndexTombstones != 1 {
		t.Fatalf("RunIndex live/tomb = %d/%d, want 1/1 (sd=%+v)", runSD.RunIndexLive, runSD.RunIndexTombstones, runSD)
	}
	if runSD.RunIndexCapacity < 64 || runSD.RunIndexBytes <= 0 || runSD.RunIndexMaxSprigFillRatio <= 0 {
		t.Fatalf("unexpected RunIndex stats in ShardDebug: %+v", runSD)
	}
	if runSD.HotSlabBytes <= 0 || runSD.HotSlabCapacity != 2*engine.SlabSize {
		t.Fatalf("HotSlab bytes/capacity = %d/%d, want >0 / %d", runSD.HotSlabBytes, runSD.HotSlabCapacity, 2*engine.SlabSize)
	}

	raw, err := json.Marshal(runSD)
	if err != nil {
		t.Fatalf("json.Marshal(ShardDebug): %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	for _, key := range []string{
		"run_index_live",
		"run_index_tombstones",
		"run_index_capacity",
		"run_index_bytes",
		"run_index_max_sprig_fill_ratio",
		"hot_slab_bytes",
		"hot_slab_capacity",
	} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("expected JSON field %q in ShardDebug JSON: %s", key, string(raw))
		}
	}
}

func TestNodeStatusVoterFromLiveTable(t *testing.T) {
	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	mt := NewMemTransport(clk)
	ctx := context.Background()

	// Node starts with static cfg.Voter == false (matching --join mode before
	// Raft promotion).
	node, err := NewNode(NodeConfig{
		NodeID:      "n-join",
		Addr:        "addr-n-join",
		AZ:          "az-a",
		BootID:      "n-join-boot-1",
		Voter:       false,
		DataDir:     t.TempDir(),
		Clock:       clk,
		Coordinator: coord,
		Transport:   mt.Client("addr-n-join"),
		KeyTTL:      time.Hour,
		ClaimTTL:    time.Minute,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	t.Cleanup(func() { _ = node.Close() })

	// 1. Before node appears in the routing table, fall back to cfg.Voter (false).
	if st := node.Status(); st.Voter {
		t.Fatalf("expected Voter=false before table entry, got true")
	}

	// 2. Initialize table with n-join present as a live voter (Voter=true).
	tbl, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           1,
		NumRunShards: 1,
		Nodes: []NodeRow{
			{ID: "n-join", Addr: "addr-n-join", AZ: "az-a", BootID: "n-join-boot-1", Voter: true},
		},
	})
	if err != nil {
		t.Fatalf("CmdInit: %v", err)
	}
	if st := node.Status(); !st.Voter {
		t.Fatalf("expected Voter=true once Table.Nodes[n-join].Voter=true, got false")
	}

	// 3. Demote n-join to non-voter in the routing table and verify Status().Voter flips to false.
	demoted := tbl.Clone()
	demoted.Version++
	row := demoted.Nodes["n-join"]
	row.Voter = false
	demoted.Nodes["n-join"] = row
	coord.mu.Lock()
	coord.table = demoted
	coord.mu.Unlock()

	if st := node.Status(); st.Voter {
		t.Fatalf("expected Voter=false after demotion in Table.Nodes, got true")
	}
}

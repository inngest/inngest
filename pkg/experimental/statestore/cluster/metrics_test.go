package cluster

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

var (
	clusterMetricsSetupOnce sync.Once
	clusterManualReader     *sdkmetric.ManualReader
)

func init() {
	ensureClusterTestMeterProvider()
}

func ensureClusterTestMeterProvider() *sdkmetric.ManualReader {
	clusterMetricsSetupOnce.Do(func() {
		clusterManualReader = sdkmetric.NewManualReader()
		otel.SetMeterProvider(sdkmetric.NewMeterProvider(
			sdkmetric.WithReader(clusterManualReader),
		))
	})
	return clusterManualReader
}

type collectedClusterPoint struct {
	name      string
	attrs     attribute.Set
	value     int64
	histCount uint64
	isHist    bool
}

func collectClusterMetricPoints(t testing.TB, prefix string) []collectedClusterPoint {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := ensureClusterTestMeterProvider().Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}
	var out []collectedClusterPoint
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if !strings.HasPrefix(m.Name, prefix) {
				continue
			}
			switch d := m.Data.(type) {
			case metricdata.Gauge[int64]:
				for _, p := range d.DataPoints {
					out = append(out, collectedClusterPoint{name: m.Name, attrs: p.Attributes, value: p.Value})
				}
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					out = append(out, collectedClusterPoint{name: m.Name, attrs: p.Attributes, value: p.Value})
				}
			case metricdata.Histogram[int64]:
				for _, p := range d.DataPoints {
					out = append(out, collectedClusterPoint{name: m.Name, attrs: p.Attributes, histCount: p.Count, isHist: true})
				}
			}
		}
	}
	return out
}

func attrsMatch(set attribute.Set, tags map[string]string) bool {
	for k, v := range tags {
		got, ok := set.Value(attribute.Key(k))
		if !ok || got.Emit() != v {
			return false
		}
	}
	return true
}

func clusterMetricValue(t testing.TB, name string, tags map[string]string) (int64, bool) {
	t.Helper()
	var (
		total int64
		found bool
	)
	for _, p := range collectClusterMetricPoints(t, name) {
		if p.name != name || p.isHist {
			continue
		}
		if attrsMatch(p.attrs, tags) {
			total += p.value
			found = true
		}
	}
	return total, found
}

func clusterGaugeValue(t testing.TB, name string, tags map[string]string) (int64, bool) {
	t.Helper()
	for _, p := range collectClusterMetricPoints(t, name) {
		if p.name != name || p.isHist {
			continue
		}
		if attrsMatch(p.attrs, tags) {
			return p.value, true
		}
	}
	return 0, false
}

func clusterHistCount(t testing.TB, name string, tags map[string]string) (uint64, bool) {
	t.Helper()
	var (
		total uint64
		found bool
	)
	for _, p := range collectClusterMetricPoints(t, name) {
		if p.name != name || !p.isHist {
			continue
		}
		if attrsMatch(p.attrs, tags) {
			total += p.histCount
			found = true
		}
	}
	return total, found
}

func assertLowCardinalityTags(t testing.TB) {
	t.Helper()
	forbidden := map[string]bool{
		"node_id":    true,
		"shard_id":   true,
		"run_id":     true,
		"tenant":     true,
		"account_id": true,
		"key":        true,
	}
	for _, p := range collectClusterMetricPoints(t, "inngest_statestore_") {
		iter := p.attrs.Iter()
		for iter.Next() {
			k := string(iter.Attribute().Key)
			if forbidden[k] {
				t.Fatalf("metric %s contains forbidden high-cardinality tag %q=%q", p.name, k, iter.Attribute().Value.Emit())
			}
		}
	}
}

func testSmallEngineOpts() []engine.Option {
	return []engine.Option{
		engine.WithArenaBytes(8 << 20),
		engine.WithMaxOverflowBytes(16 << 20),
		engine.WithMaxRuns(512),
	}
}

type metricsTCPCluster struct {
	coord      *MemCoordinator
	nodes      map[string]*Node
	transports map[string]*tcp.Transport
	clientTr   *tcp.Transport
	client     *Client
	cancel     context.CancelFunc
}

func newMetricsTCPCluster(t *testing.T, numRun, numIdem, numKV int, kvOverlayBytes int64) *metricsTCPCluster {
	t.Helper()
	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)

	nodeIDs := []string{"n1", "n2"}
	azs := []string{"az-a", "az-b"}
	transports := make(map[string]*tcp.Transport, len(nodeIDs))
	addrs := make(map[string]string, len(nodeIDs))
	nodes := make(map[string]*Node, len(nodeIDs))

	var handlerMu sync.RWMutex
	handlers := make(map[string]Handler, len(nodeIDs))

	for _, id := range nodeIDs {
		tr := tcp.New(tcp.Config{
			ControlStreamsPerNode: 2,
			BulkStreamsPerNode:    2,
		})
		nodeID := id
		addr, err := tr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			handlerMu.RLock()
			h := handlers[nodeID]
			handlerMu.RUnlock()
			if h == nil {
				return 0, nil, ErrPeerUnavailable
			}
			return h(ctx, msgID, payload)
		})
		if err != nil {
			t.Fatalf("tcp listen %s: %v", id, err)
		}
		transports[id] = tr
		addrs[id] = addr
	}

	initNodes := make([]NodeRow, len(nodeIDs))
	for i, id := range nodeIDs {
		initNodes[i] = NodeRow{
			ID:     id,
			Addr:   addrs[id],
			AZ:     azs[i],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	if _, err := coord.Propose(ctx, Command{
		Type:          CmdInit,
		Nodes:         initNodes,
		RF:            2,
		NumRunShards:  numRun,
		NumIdemShards: numIdem,
		NumKVShards:   numKV,
	}); err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	for i, id := range nodeIDs {
		node, err := NewNode(NodeConfig{
			NodeID:                  id,
			Addr:                    addrs[id],
			AZ:                      azs[i],
			BootID:                  id + "-boot-1",
			Voter:                   true,
			DataDir:                 t.TempDir(),
			Clock:                   clk,
			Coordinator:             coord,
			Transport:               transports[id],
			ReportInterval:          50 * time.Millisecond,
			KeyTTL:                  time.Hour,
			ClaimTTL:                time.Minute,
			EngineOpts:              testSmallEngineOpts(),
			KVUseMemEngine:          true,
			KVOverlayBytes:          kvOverlayBytes,
			KVCommitPersistInterval: 50 * time.Millisecond,
		})
		if err != nil {
			cancel()
			t.Fatalf("NewNode %s: %v", id, err)
		}
		nodes[id] = node
		handlerMu.Lock()
		handlers[id] = node.HandleRPC
		handlerMu.Unlock()
	}

	for _, id := range nodeIDs {
		if err := nodes[id].Start(ctx); err != nil {
			cancel()
			t.Fatalf("Start %s: %v", id, err)
		}
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		tbl := coord.Table()
		allOpen := tbl != nil && len(tbl.Shards) > 0
		for _, sr := range tbl.Shards {
			p := nodes[sr.Primary]
			if p == nil {
				allOpen = false
				break
			}
			rep := p.Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				allOpen = false
				break
			}
		}
		if allOpen {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("timed out waiting for all primaries to open")
		}
		time.Sleep(15 * time.Millisecond)
	}

	clientTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	client, err := NewClient(ClientConfig{
		Transport:    clientTr,
		Coordinator:  coord,
		Clock:        clk,
		MaxRetries:   4,
		RetryBackoff: 5 * time.Millisecond,
	})
	if err != nil {
		cancel()
		t.Fatalf("NewClient: %v", err)
	}

	c := &metricsTCPCluster{
		coord:      coord,
		nodes:      nodes,
		transports: transports,
		clientTr:   clientTr,
		client:     client,
		cancel:     cancel,
	}
	t.Cleanup(func() {
		c.cancel()
		_ = c.clientTr.Close()
		for _, n := range c.nodes {
			_ = n.Close()
		}
		for _, tr := range c.transports {
			_ = tr.Close()
		}
	})
	return c
}

func makeTestTenantKey(kind kvstore.Kind, tenant, ns, name string) kvstore.Key {
	var tb [32]byte
	copy(tb[:], tenant)
	k, err := kvstore.NewKey(tb, kind, ns, name)
	if err != nil {
		panic(err)
	}
	return k
}

func TestNodeMetricsLiveRunCensus(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1700000000, 0))
	rng := sim.NewRand(5221)
	n, sid := newSingleRunShardNodeForWatermarkTest(t, clk, sim.NewSimFS(rng), func(cfg *NodeConfig) {
		cfg.RunMaintInterval = 5 * time.Minute
	})
	eng := n.Engine(sid)
	id := rng.NewULID(uint64(clk.NowMS() - time.Hour.Milliseconds()))
	_, err := eng.CreateRecord(t.Context(), makeLoadCreateReq(id))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		clk.Advance(10 * time.Second)
		_, err := n.SendReport(t.Context())
		return err == nil && eng.LiveRunCensus().Runs[2] == 1
	}, 5*time.Second, time.Millisecond)

	for _, open := range []bool{true, false} {
		n.FlushMetrics(t.Context(), open)
		for metric, want := range map[string]int64{"run_live_by_age": 1, "run_live_bytes_by_age": 4096} {
			if !open {
				want = 0
			}
			got, ok := clusterGaugeValue(t, "inngest_statestore_"+metric, map[string]string{"age": "1h_6h"})
			require.True(t, ok)
			require.Equal(t, want, got)
		}
	}
}

func TestNodeMetricsRunIdemKVAndTransport(t *testing.T) {
	c := newMetricsTCPCluster(t, 1, 1, 2, 16<<20)
	ctx := context.Background()

	// Capture baseline counter/histogram totals since the OTel meter provider is process-global.
	beforeRunCreate, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "create_run", "status": "ok", "shard_kind": "run"})
	beforeIdemClaim, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "idem_claim", "status": "ok", "shard_kind": "idem"})
	beforeKVSet, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "kv_set", "status": "ok", "shard_kind": "kv"})
	beforeKVGet, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "kv_get", "status": "ok", "shard_kind": "kv"})
	beforeNotPrimaryRej, _ := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{"shard_kind": "kv", "reason": "not_primary"})
	beforeLimitRej, _ := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{"shard_kind": "kv", "reason": "limit_exceeded"})
	beforeWALFsync, _ := clusterHistCount(t, "inngest_statestore_wal_fsync_duration", nil)
	beforeQuorumRun, _ := clusterHistCount(t, "inngest_statestore_quorum_commit_duration", map[string]string{"shard_kind": "run", "result": "ok"})
	beforeQuorumKV, _ := clusterHistCount(t, "inngest_statestore_quorum_commit_duration", map[string]string{"shard_kind": "kv", "result": "ok"})
	beforePayloadWriteKV, _ := clusterMetricValue(t, "inngest_statestore_payload_bytes_total", map[string]string{"shard_kind": "kv", "direction": "write"})
	beforePayloadReadKV, _ := clusterMetricValue(t, "inngest_statestore_payload_bytes_total", map[string]string{"shard_kind": "kv", "direction": "read"})
	beforeRPCSent, _ := clusterMetricValue(t, "inngest_statestore_rpc_sent_bytes_total", nil)
	beforeRPCRecv, _ := clusterMetricValue(t, "inngest_statestore_rpc_received_bytes_total", nil)
	beforeLeaseOK, _ := clusterMetricValue(t, "inngest_statestore_lease_renewals_total", map[string]string{"result": "ok"})
	beforeKVPersistHist, _ := clusterHistCount(t, "inngest_statestore_kv_persist_duration", nil)

	// 1. Run + Idem operations.
	runID := ulid.Make()
	_, err := c.client.CreateRecord(ctx, record.CreateRecordReq{
		ID:     runID,
		Meta:   record.RecordMeta{ID: runID, Body: []byte(`{"status":"running"}`)},
		Events: [][]byte{[]byte(`{"name":"test/ev"}`)},
		Keys: record.RecordKeys{
			GlobalKey: &record.GlobalKeyRef{Namespace: "acct-metrics", Key: "idem-key-1"},
		},
	})
	if err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}
	if _, err := c.client.AppendItem(ctx, record.AppendItemReq{
		ID:     runID,
		ItemID: "step-1",
		Data:   bytes.Repeat([]byte("a"), 2048),
	}); err != nil {
		t.Fatalf("AppendItem: %v", err)
	}
	if _, err := c.client.LoadSections(ctx, runID, record.SectionMeta|record.SectionItems); err != nil {
		t.Fatalf("LoadSections: %v", err)
	}
	if ok, err := c.client.RecordExists(ctx, runID); err != nil || !ok {
		t.Fatalf("RecordExists: ok=%v err=%v", ok, err)
	}

	// 2. KV operations.
	valKey := makeTestTenantKey(kvstore.KindValue, "tenant-alpha", "ns1", "k1")
	valPayload := bytes.Repeat([]byte("v"), 4096)
	if _, err := c.client.KVSet(ctx, kvstore.SetReq{
		Key:   valKey,
		Value: valPayload,
		TTL:   time.Hour,
	}); err != nil {
		t.Fatalf("KVSet: %v", err)
	}
	if _, got, err := c.client.KVGet(ctx, valKey); err != nil || len(got) != len(valPayload) {
		t.Fatalf("KVGet: len=%d err=%v", len(got), err)
	}

	// Trigger limit_exceeded on KV list push (MaxItems=1, second push fails with ErrFull -> limit_exceeded).
	listKey := makeTestTenantKey(kvstore.KindList, "tenant-alpha", "ns1", "list1")
	if _, err := c.client.KVListPush(ctx, kvstore.PushReq{
		Key:      listKey,
		Item:     kvstore.Item{ID: "i1", Value: []byte("one")},
		MaxItems: 1,
		TTL:      time.Hour,
	}); err != nil {
		t.Fatalf("KVListPush 1: %v", err)
	}
	if _, err := c.client.KVListPush(ctx, kvstore.PushReq{
		Key:      listKey,
		Item:     kvstore.Item{ID: "i2", Value: []byte("two")},
		MaxItems: 1,
		TTL:      time.Hour,
	}); !errors.Is(err, kvstore.ErrFull) {
		t.Fatalf("expected ErrFull on second KVListPush, got %v", err)
	}

	// Trigger not_primary rejection directly on the follower for valKey's shard.
	tbl := c.coord.Table()
	kvSR, ok := tbl.RouteKVKey(valKey)
	if !ok {
		t.Fatalf("RouteKVKey failed")
	}
	followerID := "n2"
	if kvSR.Primary == "n2" {
		followerID = "n1"
	}
	reqBytes, err := EncodeKVGetReq(KVGetReq{
		Header: ClientHeader{ShardID: kvSR.ShardID, Epoch: kvSR.Epoch, TableVersion: tbl.Version},
		Key:    valKey,
	})
	if err != nil {
		t.Fatalf("EncodeKVGetReq: %v", err)
	}
	_, respBytes, err := c.nodes[followerID].HandleRPC(ctx, MsgKVGet, reqBytes)
	if err != nil {
		t.Fatalf("follower HandleRPC: %v", err)
	}
	getResp, err := DecodeKVGetResp(respBytes)
	if err != nil {
		t.Fatalf("DecodeKVGetResp: %v", err)
	}
	if !errors.Is(DecodeWireError(getResp.Err), ErrNotPrimary) {
		t.Fatalf("expected ErrNotPrimary from follower, got %v", DecodeWireError(getResp.Err))
	}

	// Persist KV commits on both nodes to record kv_persist_duration / latency gauges.
	for _, n := range c.nodes {
		if err := n.PersistKVCommitsNow(); err != nil {
			t.Fatalf("PersistKVCommitsNow(%s): %v", n.ID(), err)
		}
	}

	// Flush metrics on both nodes.
	for _, n := range c.nodes {
		n.FlushMetrics(ctx, true)
	}

	// Verify counters, histograms, WAL, TCP transport, storage, KV, and replication metrics.
	if got, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "create_run", "status": "ok", "shard_kind": "run"}); got <= beforeRunCreate {
		t.Fatalf("expected create_run ops_total > %d, got %d", beforeRunCreate, got)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "idem_claim", "status": "ok", "shard_kind": "idem"}); got <= beforeIdemClaim {
		t.Fatalf("expected idem_claim ops_total > %d, got %d", beforeIdemClaim, got)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "kv_set", "status": "ok", "shard_kind": "kv"}); got <= beforeKVSet {
		t.Fatalf("expected kv_set ops_total > %d, got %d", beforeKVSet, got)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "kv_get", "status": "ok", "shard_kind": "kv"}); got <= beforeKVGet {
		t.Fatalf("expected kv_get ops_total > %d, got %d", beforeKVGet, got)
	}
	if got, _ := clusterHistCount(t, "inngest_statestore_op_duration", map[string]string{"op": "kv_set", "shard_kind": "kv"}); got == 0 {
		t.Fatalf("expected kv_set op_duration histogram count > 0")
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{"shard_kind": "kv", "reason": "not_primary"}); got <= beforeNotPrimaryRej {
		t.Fatalf("expected not_primary rejections > %d, got %d", beforeNotPrimaryRej, got)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{"shard_kind": "kv", "reason": "limit_exceeded"}); got <= beforeLimitRej {
		t.Fatalf("expected limit_exceeded rejections > %d, got %d", beforeLimitRej, got)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_payload_bytes_total", map[string]string{"shard_kind": "kv", "direction": "write"}); got < beforePayloadWriteKV+int64(len(valPayload)) {
		t.Fatalf("expected kv write payload bytes >= %d, got %d", beforePayloadWriteKV+int64(len(valPayload)), got)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_payload_bytes_total", map[string]string{"shard_kind": "kv", "direction": "read"}); got < beforePayloadReadKV+int64(len(valPayload)) {
		t.Fatalf("expected kv read payload bytes >= %d, got %d", beforePayloadReadKV+int64(len(valPayload)), got)
	}
	if got, _ := clusterHistCount(t, "inngest_statestore_payload_bytes", map[string]string{"shard_kind": "kv", "direction": "write"}); got == 0 {
		t.Fatalf("expected kv write payload_bytes histogram count > 0")
	}

	// WAL metrics.
	if got, ok := clusterGaugeValue(t, "inngest_statestore_wal_bytes", nil); !ok || got <= 0 {
		t.Fatalf("expected wal_bytes > 0, got %d (ok=%v)", got, ok)
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_wal_segments", map[string]string{"state": "active"}); !ok || got < 1 {
		t.Fatalf("expected active wal_segments >= 1, got %d (ok=%v)", got, ok)
	}
	if got, _ := clusterHistCount(t, "inngest_statestore_wal_fsync_duration", nil); got <= beforeWALFsync {
		t.Fatalf("expected wal_fsync_duration count > %d, got %d", beforeWALFsync, got)
	}

	// TCP transport metrics.
	if got, ok := clusterGaugeValue(t, "inngest_statestore_rpc_connections", nil); !ok || got <= 0 {
		t.Fatalf("expected rpc_connections > 0, got %d (ok=%v)", got, ok)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_rpc_sent_bytes_total", nil); got <= beforeRPCSent {
		t.Fatalf("expected rpc_sent_bytes_total > %d, got %d", beforeRPCSent, got)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_rpc_received_bytes_total", nil); got <= beforeRPCRecv {
		t.Fatalf("expected rpc_received_bytes_total > %d, got %d", beforeRPCRecv, got)
	}
	if _, ok := clusterGaugeValue(t, "inngest_statestore_transport_handler_slots_in_use", map[string]string{"lane": "control"}); !ok {
		t.Fatalf("expected transport_handler_slots_in_use{lane=control} gauge")
	}

	// Storage engine + KV + Replication metrics.
	if got, ok := clusterGaugeValue(t, "inngest_statestore_live_records", map[string]string{"tier": "all", "shard_kind": "run"}); !ok || got < 1 {
		t.Fatalf("expected live_records >= 1, got %d (ok=%v)", got, ok)
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_run_index_entries", map[string]string{"state": "live"}); !ok || got < 1 {
		t.Fatalf("expected run_index_entries{state=live} >= 1, got %d (ok=%v)", got, ok)
	}
	if _, ok := clusterGaugeValue(t, "inngest_statestore_run_index_entries", map[string]string{"state": "tombstone"}); !ok {
		t.Fatalf("expected run_index_entries{state=tombstone} gauge")
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_run_index_capacity", nil); !ok || got <= 0 {
		t.Fatalf("expected run_index_capacity > 0, got %d (ok=%v)", got, ok)
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_run_index_bytes", nil); !ok || got <= 0 {
		t.Fatalf("expected run_index_bytes > 0, got %d (ok=%v)", got, ok)
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_run_index_max_sprig_fill_permille", nil); !ok || got < 0 || got > 1000 {
		t.Fatalf("expected run_index_max_sprig_fill_permille in [0, 1000], got %d (ok=%v)", got, ok)
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_hot_slab_bytes", map[string]string{"shard_kind": "run"}); !ok || got <= 0 {
		t.Fatalf("expected hot_slab_bytes > 0, got %d (ok=%v)", got, ok)
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_hot_slab_capacity_bytes", map[string]string{"shard_kind": "run"}); !ok || got < engine.SlabSize {
		t.Fatalf("expected hot_slab_capacity_bytes >= %d, got %d (ok=%v)", engine.SlabSize, got, ok)
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_kv_overlay_budget_bytes", nil); !ok || got <= 0 {
		t.Fatalf("expected kv_overlay_budget_bytes > 0, got %d (ok=%v)", got, ok)
	}
	if _, ok := clusterGaugeValue(t, "inngest_statestore_kv_apply_lag_lsn", nil); !ok {
		t.Fatalf("expected kv_apply_lag_lsn gauge")
	}
	if _, ok := clusterGaugeValue(t, "inngest_statestore_kv_persist_latency_us", nil); !ok {
		t.Fatalf("expected kv_persist_latency_us gauge")
	}
	if got, _ := clusterHistCount(t, "inngest_statestore_kv_persist_duration", nil); got <= beforeKVPersistHist {
		t.Fatalf("expected kv_persist_duration count > %d, got %d", beforeKVPersistHist, got)
	}
	if got, _ := clusterHistCount(t, "inngest_statestore_quorum_commit_duration", map[string]string{"shard_kind": "run", "result": "ok"}); got <= beforeQuorumRun {
		t.Fatalf("expected run quorum_commit_duration count > %d, got %d", beforeQuorumRun, got)
	}
	if got, _ := clusterHistCount(t, "inngest_statestore_quorum_commit_duration", map[string]string{"shard_kind": "kv", "result": "ok"}); got <= beforeQuorumKV {
		t.Fatalf("expected kv quorum_commit_duration count > %d, got %d", beforeQuorumKV, got)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_lease_renewals_total", map[string]string{"result": "ok"}); got <= beforeLeaseOK {
		t.Fatalf("expected lease_renewals_total > %d, got %d", beforeLeaseOK, got)
	}
	if _, ok := clusterHistCount(t, "inngest_statestore_replication_lag_lsn", map[string]string{"shard_kind": "run"}); !ok {
		t.Fatalf("expected replication_lag_lsn histogram")
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_node_degraded", nil); !ok || got != 0 {
		t.Fatalf("expected node_degraded=0, got %d (ok=%v)", got, ok)
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_table_version", nil); !ok || got < 1 {
		t.Fatalf("expected table_version >= 1, got %d (ok=%v)", got, ok)
	}

	assertLowCardinalityTags(t)

	// FlushMetrics(ctx, false) must zero all live gauges cleanly.
	c.nodes["n1"].FlushMetrics(ctx, false)
	for _, check := range []struct {
		name string
		tags map[string]string
	}{
		{"inngest_statestore_wal_bytes", nil},
		{"inngest_statestore_wal_segments", map[string]string{"state": "active"}},
		{"inngest_statestore_rpc_connections", nil},
		{"inngest_statestore_rpc_in_flight", map[string]string{"shard_kind": "kv"}},
		{"inngest_statestore_kv_overlay_bytes", nil},
		{"inngest_statestore_kv_apply_lag_lsn", nil},
		{"inngest_statestore_kv_persist_latency_us", nil},
		{"inngest_statestore_live_records", map[string]string{"tier": "all", "shard_kind": "run"}},
		{"inngest_statestore_run_index_entries", map[string]string{"state": "live"}},
		{"inngest_statestore_run_index_entries", map[string]string{"state": "tombstone"}},
		{"inngest_statestore_run_index_capacity", nil},
		{"inngest_statestore_run_index_bytes", nil},
		{"inngest_statestore_run_index_max_sprig_fill_permille", nil},
		{"inngest_statestore_hot_slab_bytes", map[string]string{"shard_kind": "run"}},
		{"inngest_statestore_hot_slab_capacity_bytes", map[string]string{"shard_kind": "run"}},
		{"inngest_statestore_table_version", nil},
		{"inngest_statestore_node_degraded", nil},
		{"inngest_statestore_shards_single_copy", map[string]string{"shard_kind": "kv"}},
		{"inngest_statestore_primaries_not_open", map[string]string{"shard_kind": "kv"}},
	} {
		got, ok := clusterGaugeValue(t, check.name, check.tags)
		if !ok || got != 0 {
			t.Fatalf("expected %s(%v) == 0 after FlushMetrics(false), got %d (ok=%v)", check.name, check.tags, got, ok)
		}
	}
}

func TestNodeMetricsOverlayFullDegradedSingleCopyAndRetries(t *testing.T) {
	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	tr := NewMemTransport(clk)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	initNodes := []NodeRow{
		{ID: "n1", Addr: "addr-n1", AZ: "az-a", BootID: "n1-b1", Voter: true},
		{ID: "n2", Addr: "addr-n2", AZ: "az-b", BootID: "n2-b1", Voter: true},
	}
	if _, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		Nodes:        initNodes,
		RF:           2,
		NumRunShards: 1,
		NumKVShards:  1,
	}); err != nil {
		t.Fatalf("CmdInit: %v", err)
	}

	nodes := make(map[string]*Node, 2)
	for _, nr := range initNodes {
		n, err := NewNode(NodeConfig{
			NodeID:                  nr.ID,
			Addr:                    nr.Addr,
			AZ:                      nr.AZ,
			BootID:                  nr.BootID,
			Voter:                   true,
			DataDir:                 t.TempDir(),
			Clock:                   clk,
			Coordinator:             coord,
			Transport:               tr.Client(nr.Addr),
			ReportInterval:          40 * time.Millisecond,
			KeyTTL:                  time.Hour,
			ClaimTTL:                time.Minute,
			EngineOpts:              testSmallEngineOpts(),
			KVUseMemEngine:          true,
			KVOverlayBytes:          64 << 10, // tight 64 KiB budget to trigger ErrOverlayFull
			KVOverlayPressureBytes:  16 << 10,
			KVCommitPersistInterval: time.Hour, // keep overlay unapplied until we persist explicitly
		})
		if err != nil {
			t.Fatalf("NewNode %s: %v", nr.ID, err)
		}
		nodes[nr.ID] = n
		tr.Register(nr.Addr, n.HandleRPC)
		t.Cleanup(func() { _ = n.Close() })
	}

	for _, n := range nodes {
		if err := n.Start(ctx); err != nil {
			t.Fatalf("Start %s: %v", n.ID(), err)
		}
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		tbl := coord.Table()
		ready := true
		for _, sr := range tbl.Shards {
			rep := nodes[sr.Primary].Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				ready = false
				break
			}
		}
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("primaries did not open")
		}
		time.Sleep(10 * time.Millisecond)
	}

	client, err := NewClient(ClientConfig{
		Transport:    tr,
		Coordinator:  coord,
		Clock:        clk,
		MaxRetries:   2,
		RetryBackoff: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	beforeOverlayFullRej, _ := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{"shard_kind": "kv", "reason": "overlay_full"})
	beforeOverlayRetries, _ := clusterMetricValue(t, "inngest_statestore_client_retries_total", map[string]string{"op": "kv_set", "reason": "overlay_full"})

	// Fill the 64 KiB overlay until kvstore.ErrOverlayFull triggers.
	// Note that kvCommitPersistLoop wakes early on pressure, so pause persist by
	// sending a single value larger than the 64 KiB overlay budget (which is rejected
	// deterministically with ErrOverlayFull before staging!).
	bigKey := makeTestTenantKey(kvstore.KindValue, "tenant-burst", "ns", "too-big-for-overlay")
	_, err = client.KVSet(ctx, kvstore.SetReq{
		Key:   bigKey,
		Value: bytes.Repeat([]byte("x"), 80<<10),
		TTL:   time.Hour,
	})
	if !errors.Is(err, kvstore.ErrOverlayFull) {
		t.Fatalf("expected ErrOverlayFull, got %v", err)
	}

	// Write a smaller value that fits in the overlay so overlay_bytes > 0.
	fitKey := makeTestTenantKey(kvstore.KindValue, "tenant-fit", "ns", "fit-key")
	if _, err := client.KVSet(ctx, kvstore.SetReq{
		Key:   fitKey,
		Value: bytes.Repeat([]byte("y"), 12<<10),
		TTL:   time.Hour,
	}); err != nil {
		t.Fatalf("KVSet fit: %v", err)
	}

	// Force-shrink the KV shard to single copy (RF=2, len(InSync)==1) and mark primary degraded.
	tbl := coord.Table()
	kvSR, _ := tbl.RouteKVKey(fitKey)
	followerID := "n2"
	if kvSR.Primary == "n2" {
		followerID = "n1"
	}
	if _, err := coord.Propose(ctx, Command{
		Type:          CmdShrinkInSync,
		ShardID:       kvSR.ShardID,
		ExpectedEpoch: kvSR.Epoch,
		ExpectedTerm:  kvSR.Term,
		NodeID:        followerID,
		Force:         true,
	}); err != nil {
		t.Fatalf("CmdShrinkInSync: %v", err)
	}
	degraded := true
	if _, err := coord.Propose(ctx, Command{
		Type:     CmdSetNodeDegraded,
		NodeID:   kvSR.Primary,
		Degraded: &degraded,
	}); err != nil {
		t.Fatalf("CmdSetNodeDegraded: %v", err)
	}

	primaryNode := nodes[kvSR.Primary]
	if err := primaryNode.ReconcileTable(ctx, coord.Table()); err != nil {
		t.Fatalf("ReconcileTable: %v", err)
	}
	primaryNode.FlushMetrics(ctx, true)

	if got, _ := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{"shard_kind": "kv", "reason": "overlay_full"}); got <= beforeOverlayFullRej {
		t.Fatalf("expected overlay_full rejection > %d, got %d", beforeOverlayFullRej, got)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_client_retries_total", map[string]string{"op": "kv_set", "reason": "overlay_full"}); got <= beforeOverlayRetries {
		t.Fatalf("expected client_retries_total{reason=overlay_full} > %d, got %d", beforeOverlayRetries, got)
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_shards_single_copy", map[string]string{"shard_kind": "kv"}); !ok || got < 1 {
		t.Fatalf("expected shards_single_copy{shard_kind=kv} >= 1, got %d (ok=%v)", got, ok)
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_node_degraded", nil); !ok || got != 1 {
		t.Fatalf("expected node_degraded == 1, got %d (ok=%v)", got, ok)
	}

	// Verify FlushMetrics(false) clears degraded and single-copy gauges.
	primaryNode.FlushMetrics(ctx, false)
	if got, ok := clusterGaugeValue(t, "inngest_statestore_node_degraded", nil); !ok || got != 0 {
		t.Fatalf("expected node_degraded == 0 after shutdown flush, got %d (ok=%v)", got, ok)
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_shards_single_copy", map[string]string{"shard_kind": "kv"}); !ok || got != 0 {
		t.Fatalf("expected shards_single_copy == 0 after shutdown flush, got %d (ok=%v)", got, ok)
	}
}

func TestEstimateLagBytesOverflow(t *testing.T) {
	tests := []struct {
		name     string
		ackedLSN uint64
		lagLSN   uint64
		ts       TailStats
		want     int64
		minWant  int64
	}{
		{
			name:   "zero lag",
			lagLSN: 0,
			ts:     TailStats{Records: 10, Bytes: 1024},
			want:   0,
		},
		{
			name:   "empty tail",
			lagLSN: 100,
			ts:     TailStats{Records: 0, Bytes: 0},
			want:   0,
		},
		{
			name:     "normal proportional estimate",
			ackedLSN: 50,
			lagLSN:   10,
			ts:       TailStats{MinLSN: 40, Records: 20, Bytes: 4000},
			want:     2000,
		},
		{
			name:     "acked behind tail min floors to tail bytes",
			ackedLSN: 5,
			lagLSN:   2,
			ts:       TailStats{MinLSN: 10, Records: 100, Bytes: 8192},
			want:     8192,
		},
		{
			name:     "huge lagLSN times bytes clamps to MaxInt64",
			ackedLSN: 1,
			lagLSN:   1 << 40,
			ts:       TailStats{MinLSN: 10, Records: 1, Bytes: 1 << 30},
			want:     math.MaxInt64,
		},
		{
			name:     "max uint64 lag clamps to MaxInt64",
			ackedLSN: 0,
			lagLSN:   math.MaxUint64,
			ts:       TailStats{MinLSN: 1, Records: 1, Bytes: 1024},
			want:     math.MaxInt64,
		},
		{
			name:     "large intermediate product that fits after division does not overflow",
			ackedLSN: 1,
			lagLSN:   1 << 45,
			ts:       TailStats{MinLSN: 1, Records: 1000, Bytes: 1 << 24},
			minWant:  1 << 58,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := estimateLagBytes(tc.ackedLSN, tc.lagLSN, tc.ts)
			if tc.minWant > 0 {
				if got < tc.minWant {
					t.Fatalf("estimateLagBytes() = %d, want >= %d", got, tc.minWant)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("estimateLagBytes() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestOverloadedRejectionMetric(t *testing.T) {
	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)

	var handlerMu sync.RWMutex
	var nodeHandler Handler

	srvTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 1,
		BulkStreamsPerNode:    1,
		MaxConcurrentHandlers: 1,
	})
	addr, err := srvTr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		handlerMu.RLock()
		h := nodeHandler
		handlerMu.RUnlock()
		if h == nil {
			return 0, nil, ErrPeerUnavailable
		}
		return h(ctx, msgID, payload)
	})
	if err != nil {
		t.Fatalf("tcp listen: %v", err)
	}
	t.Cleanup(func() { _ = srvTr.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := coord.Propose(ctx, Command{
		Type:         CmdInit,
		RF:           1,
		NumKVShards:  1,
		NumRunShards: 0,
		Nodes: []NodeRow{
			{ID: "n1", Addr: addr, AZ: "az-a", BootID: "n1-overload-1", Voter: true},
		},
	}); err != nil {
		t.Fatalf("CmdInit: %v", err)
	}

	node, err := NewNode(NodeConfig{
		NodeID:         "n1",
		Addr:           addr,
		AZ:             "az-a",
		BootID:         "n1-overload-1",
		Voter:          true,
		DataDir:        t.TempDir(),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      srvTr,
		ReportInterval: 50 * time.Millisecond,
		KeyTTL:         time.Hour,
		ClaimTTL:       time.Minute,
		KVUseMemEngine: true,
		KVOverlayBytes: 4 << 20,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	handlerMu.Lock()
	nodeHandler = node.HandleRPC
	handlerMu.Unlock()
	t.Cleanup(func() { _ = node.Close() })

	activeEntered := make(chan struct{}, 1)
	releaseActive := make(chan struct{})
	node.SetAdminDebugHandler(func(hctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if string(payload) == "block" {
			select {
			case activeEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseActive:
				return msgID, payload, nil
			case <-hctx.Done():
				return 0, nil, hctx.Err()
			}
		}
		return msgID, payload, nil
	})

	if err := node.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	cliTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 1,
		BulkStreamsPerNode:    1,
	})
	t.Cleanup(func() { _ = cliTr.Close() })

	// Warm up the control stream connection.
	if _, _, err := cliTr.Call(ctx, addr, MsgAdminStatus, []byte("warm")); err != nil {
		t.Fatalf("warmup Call: %v", err)
	}

	beforeOverloaded, _ := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{
		"shard_kind": "transport",
		"reason":     "overloaded",
	})

	// Occupy the single concurrent handler slot.
	activeDone := make(chan error, 1)
	go func() {
		_, _, callErr := cliTr.Call(ctx, addr, MsgAdminStatus, []byte("block"))
		activeDone <- callErr
	}()
	select {
	case <-activeEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for blocking handler to enter")
	}

	// Flood more requests than the 256-slot pending queue so tcp.Transport
	// rejects overflow requests with tcp.ErrOverloaded.
	const totalBurst = 272
	burstCtx, cancelBurst := context.WithCancel(ctx)
	var (
		overloadedErrs atomic.Int64
		burstWG        sync.WaitGroup
	)
	for range totalBurst {
		burstWG.Add(1)
		go func() {
			defer burstWG.Done()
			_, _, callErr := cliTr.Call(burstCtx, addr, MsgAdminStatus, []byte("burst"))
			if errors.Is(callErr, tcp.ErrOverloaded) {
				overloadedErrs.Add(1)
			}
		}()
	}

	deadline := time.Now().Add(5 * time.Second)
	for overloadedErrs.Load() < 8 {
		if time.Now().After(deadline) {
			cancelBurst()
			close(releaseActive)
			burstWG.Wait()
			t.Fatalf("timed out waiting for tcp.ErrOverloaded rejections; got %d (transport snapshot=%+v)", overloadedErrs.Load(), srvTr.MetricsSnapshot())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Flush metrics on the real Node and verify statestore_rejections_total{reason="overloaded"} incremented.
	node.FlushMetrics(ctx, true)

	gotOverloaded, found := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{
		"shard_kind": "transport",
		"reason":     "overloaded",
	})
	if !found || gotOverloaded <= beforeOverloaded {
		t.Fatalf("expected inngest_statestore_rejections_total{shard_kind=transport,reason=overloaded} > %d, got %d (found=%v, errCount=%d)",
			beforeOverloaded, gotOverloaded, found, overloadedErrs.Load())
	}
	if delta := gotOverloaded - beforeOverloaded; delta < 8 {
		t.Fatalf("expected overloaded rejection delta >= 8, got %d", delta)
	}

	assertLowCardinalityTags(t)

	// Cleanly release the blocked handler and pending calls.
	cancelBurst()
	close(releaseActive)
	if err := <-activeDone; err != nil {
		t.Fatalf("active blocker Call: %v", err)
	}
	burstWG.Wait()
}

func TestClassifyRPCErrorRunRejections(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus rpcStatus
		wantRej    rejectionReason
		wantName   string
		wantIsRej  bool
	}{
		{
			name:       "index_full",
			err:        engine.ErrIndexFull,
			wantStatus: statusLimitExceeded,
			wantRej:    rejIndexFull,
			wantName:   "index_full",
			wantIsRej:  true,
		},
		{
			name:       "slab_oom",
			err:        engine.ErrOutOfMemory,
			wantStatus: statusLimitExceeded,
			wantRej:    rejSlabOOM,
			wantName:   "slab_oom",
			wantIsRej:  true,
		},
		{
			name:       "limit_exceeded",
			err:        statestore.ErrLimitExceeded,
			wantStatus: statusLimitExceeded,
			wantRej:    rejLimitExceeded,
			wantName:   "limit_exceeded",
			wantIsRej:  true,
		},
		{
			name:       "kv_full",
			err:        kvstore.ErrFull,
			wantStatus: statusLimitExceeded,
			wantRej:    rejLimitExceeded,
			wantName:   "limit_exceeded",
			wantIsRej:  true,
		},
		{
			name:       "kv_bulk_read_limit_bare",
			err:        ErrKVBulkReadLimit,
			wantStatus: statusLimitExceeded,
			wantRej:    rejLimitExceeded,
			wantName:   "limit_exceeded",
			wantIsRej:  true,
		},
		{
			name:       "kv_bulk_read_limit_wrapped",
			err:        errors.Join(ErrKVBulkReadLimit, statestore.ErrLimitExceeded),
			wantStatus: statusLimitExceeded,
			wantRej:    rejLimitExceeded,
			wantName:   "limit_exceeded",
			wantIsRej:  true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, rej, isRej := classifyRPCError(tc.err)
			if st != tc.wantStatus || rej != tc.wantRej || isRej != tc.wantIsRej {
				t.Fatalf("classifyRPCError(%v) = (%v, %v, %v), want (%v, %v, %v)",
					tc.err, st, rej, isRej, tc.wantStatus, tc.wantRej, tc.wantIsRej)
			}
			if got := rejectionReasonNames[rej]; got != tc.wantName {
				t.Fatalf("rejectionReasonNames[%v] = %q, want %q", rej, got, tc.wantName)
			}
		})
	}

	t.Run("frame_too_large_bulk_upgrade", func(t *testing.T) {
		st, rej, isRej := classifyRPCError(tcp.ErrFrameTooLarge)
		if st != statusBulkUpgrade || rej != 0 || isRej {
			t.Fatalf("classifyRPCError(tcp.ErrFrameTooLarge) = (%v, %v, %v), want (%v, 0, false)",
				st, rej, isRej, statusBulkUpgrade)
		}
		if got := statusNames[st]; got != "bulk_upgrade" {
			t.Fatalf("statusNames[%v] = %q, want %q", st, got, "bulk_upgrade")
		}
	})
}

func TestNodeMetricsKVGetBulkUpgradeClassification(t *testing.T) {
	c := newMetricsTCPCluster(t, 0, 0, 1, 16<<20)
	ctx := context.Background()

	// Write a value larger than MaxSmallFrameBytes (256 KiB) so Client.KVGet
	// probes the control lane, gets tcp.ErrFrameTooLarge, and upgrades to bulk.
	largeKey := makeTestTenantKey(kvstore.KindValue, "tenant-bulk-metric", "ns1", "big-val")
	largePayload := bytes.Repeat([]byte("B"), 512<<10)
	if _, err := c.client.KVSet(ctx, kvstore.SetReq{
		Key:   largeKey,
		Value: largePayload,
		TTL:   time.Hour,
	}); err != nil {
		t.Fatalf("KVSet(large): %v", err)
	}

	for _, n := range c.nodes {
		n.FlushMetrics(ctx, true)
	}
	beforeBulkUpgrade, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{
		"op":         "kv_get",
		"status":     "bulk_upgrade",
		"shard_kind": "kv",
	})
	beforeKVGetOK, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{
		"op":         "kv_get",
		"status":     "ok",
		"shard_kind": "kv",
	})
	beforeKVGetErr, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{
		"op":         "kv_get",
		"status":     "error",
		"shard_kind": "kv",
	})
	beforeKVRejections, _ := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{
		"shard_kind": "kv",
	})
	beforeBulkFallbackRetries, _ := clusterMetricValue(t, "inngest_statestore_client_retries_total", map[string]string{
		"op":     "kv_get",
		"reason": "bulk_fallback",
	})

	_, got, err := c.client.KVGet(ctx, largeKey)
	if err != nil {
		t.Fatalf("KVGet(large): %v", err)
	}
	if !bytes.Equal(got, largePayload) {
		t.Fatalf("KVGet(large) payload mismatch: len=%d want=%d", len(got), len(largePayload))
	}

	for _, n := range c.nodes {
		n.FlushMetrics(ctx, true)
	}

	gotBulkUpgrade, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{
		"op":         "kv_get",
		"status":     "bulk_upgrade",
		"shard_kind": "kv",
	})
	if gotBulkUpgrade != beforeBulkUpgrade+1 {
		t.Fatalf("kv_get status=bulk_upgrade = %d, want %d", gotBulkUpgrade, beforeBulkUpgrade+1)
	}

	gotKVGetOK, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{
		"op":         "kv_get",
		"status":     "ok",
		"shard_kind": "kv",
	})
	if gotKVGetOK != beforeKVGetOK+1 {
		t.Fatalf("kv_get status=ok = %d, want %d", gotKVGetOK, beforeKVGetOK+1)
	}

	gotKVGetErr, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{
		"op":         "kv_get",
		"status":     "error",
		"shard_kind": "kv",
	})
	if gotKVGetErr != beforeKVGetErr {
		t.Fatalf("kv_get status=error incremented from %d to %d on expected bulk upgrade", beforeKVGetErr, gotKVGetErr)
	}

	gotKVRejections, _ := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{
		"shard_kind": "kv",
	})
	if gotKVRejections != beforeKVRejections {
		t.Fatalf("kv rejections_total incremented from %d to %d on expected bulk upgrade", beforeKVRejections, gotKVRejections)
	}

	gotBulkFallbackRetries, _ := clusterMetricValue(t, "inngest_statestore_client_retries_total", map[string]string{
		"op":     "kv_get",
		"reason": "bulk_fallback",
	})
	if gotBulkFallbackRetries != beforeBulkFallbackRetries+1 {
		t.Fatalf("kv_get bulk_fallback retries = %d, want %d", gotBulkFallbackRetries, beforeBulkFallbackRetries+1)
	}
}

func TestMetricsCodecTrailingBytesIgnored(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)
	mt := NewMemTransport(clk)

	node, err := NewNode(NodeConfig{
		NodeID:      "n1",
		Addr:        "addr-n1",
		AZ:          "az-a",
		BootID:      "n1-b1",
		Voter:       true,
		DataDir:     t.TempDir(),
		Clock:       clk,
		Coordinator: coord,
		Transport:   mt.Client("addr-n1"),
		KeyTTL:      time.Hour,
		ClaimTTL:    time.Minute,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	t.Cleanup(func() { _ = node.Close() })

	// Sync any previously ignored trailing bytes from earlier tests in the binary.
	node.FlushMetrics(ctx, true)
	before, _ := clusterMetricValue(t, metrics.CounterStatestoreCodecTrailingBytesIgnored, nil)

	// Decode an AdminRemoveNodeReq with 5 unknown trailing bytes.
	wire := append(EncodeAdminRemoveNodeReq(AdminRemoveNodeReq{NodeID: "node-9"}), 1, 2, 3, 4, 5)
	gotReq, err := DecodeAdminRemoveNodeReq(wire)
	if err != nil {
		t.Fatalf("DecodeAdminRemoveNodeReq with trailing bytes: %v", err)
	}
	if gotReq.NodeID != "node-9" {
		t.Fatalf("decoded NodeID = %q, want %q", gotReq.NodeID, "node-9")
	}

	node.FlushMetrics(ctx, true)
	after, ok := clusterMetricValue(t, metrics.CounterStatestoreCodecTrailingBytesIgnored, nil)
	if !ok {
		t.Fatalf("missing metric %s", metrics.CounterStatestoreCodecTrailingBytesIgnored)
	}
	if after != before+5 {
		t.Fatalf("%s = %d, want %d", metrics.CounterStatestoreCodecTrailingBytesIgnored, after, before+5)
	}

	// A second flush with no new trailing bytes must not double-emit.
	node.FlushMetrics(ctx, true)
	afterSecond, _ := clusterMetricValue(t, metrics.CounterStatestoreCodecTrailingBytesIgnored, nil)
	if afterSecond != after {
		t.Fatalf("%s double-emitted on idle flush: got %d, want %d", metrics.CounterStatestoreCodecTrailingBytesIgnored, afterSecond, after)
	}
}

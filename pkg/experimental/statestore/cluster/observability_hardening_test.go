package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

type capturedLogRecord struct {
	Level   slog.Level
	Message string
	Attrs   map[string]string
}

type testLogCaptureHandler struct {
	mu      sync.Mutex
	records []capturedLogRecord
}

func (h *testLogCaptureHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *testLogCaptureHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]string)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedLogRecord{
		Level:   r.Level,
		Message: r.Message,
		Attrs:   attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *testLogCaptureHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *testLogCaptureHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *testLogCaptureHandler) Snapshot() []capturedLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]capturedLogRecord, len(h.records))
	copy(out, h.records)
	return out
}

func (h *testLogCaptureHandler) Count(level slog.Level, substr string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Level == level && strings.Contains(r.Message, substr) {
			n++
		}
	}
	return n
}

func installTestLogCapture(t *testing.T) *testLogCaptureHandler {
	t.Helper()
	h := &testLogCaptureHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() {
		slog.SetDefault(prev)
	})
	return h
}

func makeObsKVKey(t *testing.T, name string) kvstore.Key {
	t.Helper()
	var tenant [32]byte
	copy(tenant[:], "obs-tenant")
	k, err := kvstore.NewKey(tenant, kvstore.KindValue, "obs-ns", name)
	if err != nil {
		t.Fatalf("kvstore.NewKey: %v", err)
	}
	return k
}

func TestObservabilityHardening_NodeStatusShardDebugAndFlushMetrics(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := sys.NewRealClock()
	coord := NewMemCoordinator(clk)

	// Verify NodeConfig.KVMaxConcurrentBulkReadsPerShard validation rejects negative values.
	if _, err := NewNode(NodeConfig{
		NodeID:                           "bad-node",
		DataDir:                          t.TempDir(),
		Clock:                            clk,
		KeyTTL:                           time.Hour,
		KVMaxConcurrentBulkReadsPerShard: -1,
	}); !errors.Is(err, statestore.ErrInvalidArg) {
		t.Fatalf("expected ErrInvalidArg for negative KVMaxConcurrentBulkReadsPerShard, got %v", err)
	}

	var (
		handlerMu sync.RWMutex
		h1, h2    Handler
	)
	tr1 := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	addr1, err := tr1.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		handlerMu.RLock()
		h := h1
		handlerMu.RUnlock()
		if h == nil {
			return 0, nil, ErrPeerUnavailable
		}
		return h(ctx, msgID, payload)
	})
	if err != nil {
		t.Fatalf("tcp.Listen(n1): %v", err)
	}
	defer func() { _ = tr1.Close() }()

	tr2 := tcp.New(tcp.Config{
		ControlStreamsPerNode: 2,
		BulkStreamsPerNode:    2,
	})
	addr2, err := tr2.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		handlerMu.RLock()
		h := h2
		handlerMu.RUnlock()
		if h == nil {
			return 0, nil, ErrPeerUnavailable
		}
		return h(ctx, msgID, payload)
	})
	if err != nil {
		t.Fatalf("tcp.Listen(n2): %v", err)
	}
	defer func() { _ = tr2.Close() }()

	ctrl := NewController(coord, ControllerConfig{
		Clock: clk,
	})

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: addr1, AZ: "az-a", BootID: "n1-boot-1", Voter: true},
			{ID: "n2", Addr: addr2, AZ: "az-b", BootID: "n2-boot-1", Voter: false},
		},
		RF:            2,
		NumRunShards:  1,
		NumIdemShards: 1,
		NumKVShards:   1,
	})
	if err != nil {
		t.Fatalf("CmdInit: %v", err)
	}

	// Force n1 to be primary of every shard so we have predictable primary/follower roles.
	var runSID, idemSID, kvSID uint32
	for _, sr := range tbl.Shards {
		switch sr.Kind {
		case ShardKindRun:
			runSID = sr.ShardID
		case ShardKindIdem:
			idemSID = sr.ShardID
		case ShardKindKV:
			kvSID = sr.ShardID
		}
		if sr.Primary != "n1" {
			_, err = coord.Propose(ctx, Command{
				Type:          CmdElectPrimary,
				ShardID:       sr.ShardID,
				ExpectedEpoch: sr.Epoch,
				ExpectedTerm:  sr.Term,
				NodeID:        "n1",
				NewInSync:     []string{"n1", "n2"},
			})
			if err != nil {
				t.Fatalf("elect n1 primary for shard %d: %v", sr.ShardID, err)
			}
		}
	}

	const customBulkReadCap = 17
	n1, err := NewNode(NodeConfig{
		NodeID:                           "n1",
		Addr:                             addr1,
		AZ:                               "az-a",
		BootID:                           "n1-boot-1",
		Voter:                            true,
		RF:                               2,
		DataDir:                          t.TempDir(),
		Clock:                            clk,
		Coordinator:                      coord,
		Controller:                       ctrl,
		Transport:                        tr1,
		KeyTTL:                           time.Hour,
		EngineOpts:                       testSmallEngineOpts(),
		KVCacheBytes:                     64 << 20,
		KVMemTableBytes:                  2 << 20,
		KVMinBlockCacheBytes:             8 << 20,
		KVMaxConcurrentBulkReadsPerShard: customBulkReadCap,
		ReportInterval:                   50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewNode(n1): %v", err)
	}
	handlerMu.Lock()
	h1 = n1.HandleRPC
	handlerMu.Unlock()
	defer func() { _ = n1.Close() }()

	n2, err := NewNode(NodeConfig{
		NodeID:               "n2",
		Addr:                 addr2,
		AZ:                   "az-b",
		BootID:               "n2-boot-1",
		RF:                   2,
		DataDir:              t.TempDir(),
		Clock:                clk,
		Coordinator:          coord,
		Transport:            tr2,
		KeyTTL:               time.Hour,
		EngineOpts:           testSmallEngineOpts(),
		KVCacheBytes:         64 << 20,
		KVMemTableBytes:      2 << 20,
		KVMinBlockCacheBytes: 8 << 20,
		ReportInterval:       50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewNode(n2): %v", err)
	}
	handlerMu.Lock()
	h2 = n2.HandleRPC
	handlerMu.Unlock()
	defer func() { _ = n2.Close() }()

	if err := n1.Start(ctx); err != nil {
		t.Fatalf("n1.Start: %v", err)
	}
	if err := n2.Start(ctx); err != nil {
		t.Fatalf("n2.Start: %v", err)
	}

	// Wait for all 3 primaries on n1 to be open with active leases.
	deadline := time.Now().Add(8 * time.Second)
	for {
		_, _ = n1.SendReport(ctx)
		_, _ = n2.SendReport(ctx)
		if n1.Replica(runSID).IsOpen() && n1.Replica(idemSID).IsOpen() && n1.Replica(kvSID).IsOpen() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("primaries on n1 did not open in time")
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Verify KVMaxConcurrentBulkReadsPerShard wired into mountedShard.kvBulkReadSem.
	n1.mu.RLock()
	kvMS := n1.replicas[kvSID]
	n1.mu.RUnlock()
	if kvMS == nil || cap(kvMS.kvBulkReadSem) != customBulkReadCap {
		t.Fatalf("kvBulkReadSem cap = %d, want %d", cap(kvMS.kvBulkReadSem), customBulkReadCap)
	}

	// Verify Tail.SetShardMeta was called for every mounted shard.
	for _, tc := range []struct {
		sid  uint32
		kind string
	}{
		{runSID, "run"},
		{idemSID, "idem"},
		{kvSID, "kv"},
	} {
		tail := n1.Replica(tc.sid).Tail()
		tail.mu.Lock()
		gotSID, gotKind := tail.shardID, tail.shardKind
		tail.mu.Unlock()
		if gotSID != tc.sid || gotKind != tc.kind {
			t.Fatalf("shard %d tail metadata = (%d, %q), want (%d, %q)", tc.sid, gotSID, gotKind, tc.sid, tc.kind)
		}
	}

	// Step the controller so ControllerDebug has non-zero StepsTotal.
	if err := ctrl.Step(ctx); err != nil {
		t.Fatalf("ctrl.Step: %v", err)
	}

	// Execute one KV write and one Idem claim to populate live storage state.
	kvKey := makeObsKVKey(t, "k1")
	if _, err := n1.KVShard(kvSID).Table().Set(ctx, kvstore.SetReq{Key: kvKey, Value: []byte("hello"), TTL: time.Hour}); err != nil {
		t.Fatalf("KVShard.Table().Set: %v", err)
	}
	runID := ulid.MustNew(uint64(clk.NowMS()), bytes.NewReader([]byte("0123456789abcdef")))
	if _, _, err := n1.IdemStore(idemSID).Claim(ctx, "acct-obs", "idem-k1", runID, 0); err != nil {
		t.Fatalf("IdemStore.Claim: %v", err)
	}

	// Record baseline metrics before flushing.
	beforeReclaimsOK, _ := clusterMetricValue(t, "inngest_statestore_wal_reclaims_total", map[string]string{"result": "ok"})
	beforeReconcileOK, _ := clusterMetricValue(t, "inngest_statestore_reconcile_total", map[string]string{"result": "ok"})

	if _, err := n1.ReclaimSharedWAL(); err != nil {
		t.Fatalf("ReclaimSharedWAL: %v", err)
	}
	if err := n1.ReconcileTable(ctx, coord.Table()); err != nil {
		t.Fatalf("ReconcileTable: %v", err)
	}

	// Verify NodeStatus fields.
	st := n1.Status()
	if st.ReconciledVersion < 1 {
		t.Fatalf("NodeStatus.ReconciledVersion = %d, want >= 1", st.ReconciledVersion)
	}
	if st.LastReportOKAt <= 0 {
		t.Fatalf("NodeStatus.LastReportOKAt = %d, want > 0", st.LastReportOKAt)
	}
	if st.MinLeaseRemainingMS <= 0 {
		t.Fatalf("NodeStatus.MinLeaseRemainingMS = %d, want > 0", st.MinLeaseRemainingMS)
	}
	if st.DiskFreeBytes == 0 || st.DiskTotalBytes == 0 {
		t.Fatalf("expected non-zero DiskFreeBytes/DiskTotalBytes, got free=%d total=%d", st.DiskFreeBytes, st.DiskTotalBytes)
	}
	if st.WALDiskFreeBytes == 0 || st.WALDiskTotalBytes == 0 {
		t.Fatalf("expected non-zero WALDiskFreeBytes/WALDiskTotalBytes, got free=%d total=%d", st.WALDiskFreeBytes, st.WALDiskTotalBytes)
	}
	if st.DataDiskFreeBytes == 0 || st.DataDiskTotalBytes == 0 {
		t.Fatalf("expected non-zero DataDiskFreeBytes/DataDiskTotalBytes, got free=%d total=%d", st.DataDiskFreeBytes, st.DataDiskTotalBytes)
	}
	if n1.WALHalted() {
		t.Fatalf("expected healthy node WALHalted() == false")
	}
	if n1.DiskFull() {
		t.Fatalf("expected healthy node DiskFull() == false")
	}
	for _, sid := range []uint32{runSID, idemSID, kvSID} {
		rep := n1.Replica(sid)
		if err := rep.UnhealthyError(); err != nil {
			t.Fatalf("shard %d UnhealthyError() = %v, want nil", sid, err)
		}
		if rep.ApplyStalled() {
			t.Fatalf("shard %d ApplyStalled() = true, want false", sid)
		}
	}
	if st.ReplByteBudgetLimitBytes <= 0 {
		t.Fatalf("NodeStatus.ReplByteBudgetLimitBytes = %d, want > 0", st.ReplByteBudgetLimitBytes)
	}
	if st.Controller == nil || st.Controller.StepsTotal < 1 {
		t.Fatalf("expected ControllerDebug populated with StepsTotal >= 1, got %+v", st.Controller)
	}
	if st.Transport == nil {
		t.Fatalf("expected TransportMetricsSnapshot populated")
	}

	// Verify ShardDebug fields across Run, KV, and Idem shards.
	kvSD, ok := n1.ShardDebug(kvSID)
	if !ok {
		t.Fatalf("ShardDebug(kv) not found")
	}
	if kvSD.LeaseRemainingMS <= 0 {
		t.Fatalf("KV ShardDebug.LeaseRemainingMS = %d, want > 0", kvSD.LeaseRemainingMS)
	}
	if len(kvSD.Peers) != 1 || kvSD.Peers[0].NodeID != "n2" {
		t.Fatalf("expected peer n2 in KV ShardDebug.Peers, got %+v", kvSD.Peers)
	}

	idemSD, ok := n1.ShardDebug(idemSID)
	if !ok {
		t.Fatalf("ShardDebug(idem) not found")
	}
	if idemSD.IdemOverlayItems < 0 {
		t.Fatalf("unexpected IdemOverlayItems: %d", idemSD.IdemOverlayItems)
	}

	// Simulate a recorded catchup attempt + error on n2's follower shard and verify ShardDebug exposes it.
	n2.mu.RLock()
	folMS := n2.replicas[runSID]
	n2.mu.RUnlock()
	if folMS == nil {
		t.Fatalf("expected run shard %d mounted on n2", runSID)
	}
	folMS.catchupAttempts.Add(3)
	mono, wall := n2.clockTimes()
	folMS.catchupWarn.Fail(mono, wall, errors.New("simulated catchup dial failure"))

	folSD, ok := n2.ShardDebug(runSID)
	if !ok {
		t.Fatalf("ShardDebug(run) on n2 not found")
	}
	if folSD.CatchupAttempts != 3 || folSD.CatchupConsecutiveErrs != 1 || folSD.LastCatchupErr != "simulated catchup dial failure" || folSD.LastCatchupErrAt <= 0 {
		t.Fatalf("unexpected catchup diagnostics in ShardDebug: %+v", folSD)
	}

	// Verify clean JSON marshaling for both NodeStatus and ShardDebug.
	if _, err := json.Marshal(st); err != nil {
		t.Fatalf("json.Marshal(NodeStatus): %v", err)
	}
	if _, err := json.Marshal(folSD); err != nil {
		t.Fatalf("json.Marshal(ShardDebug): %v", err)
	}

	// Flush metrics on live node and assert all new gauges & counters are exported.
	n1.FlushMetrics(ctx, true)

	for _, vol := range []string{"wal", "data"} {
		if got, ok := clusterGaugeValue(t, "inngest_statestore_disk_free_bytes", map[string]string{"volume": vol}); !ok || got <= 0 {
			t.Fatalf("inngest_statestore_disk_free_bytes{volume=%s} = (%d, %v), want > 0", vol, got, ok)
		}
		if got, ok := clusterGaugeValue(t, "inngest_statestore_disk_total_bytes", map[string]string{"volume": vol}); !ok || got <= 0 {
			t.Fatalf("inngest_statestore_disk_total_bytes{volume=%s} = (%d, %v), want > 0", vol, got, ok)
		}
		if got, ok := clusterGaugeValue(t, "inngest_statestore_disk_full", map[string]string{"volume": vol}); !ok || got != 0 {
			t.Fatalf("inngest_statestore_disk_full{volume=%s} = (%d, %v), want 0", vol, got, ok)
		}
	}
	for _, kind := range []string{"run", "idem", "kv", "queue"} {
		if got, ok := clusterGaugeValue(t, "inngest_statestore_shards_apply_stalled", map[string]string{"shard_kind": kind}); !ok || got != 0 {
			t.Fatalf("inngest_statestore_shards_apply_stalled{shard_kind=%s} = (%d, %v), want 0", kind, got, ok)
		}
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_repl_byte_budget_limit_bytes", nil); !ok || got <= 0 {
		t.Fatalf("inngest_statestore_repl_byte_budget_limit_bytes = (%d, %v), want > 0", got, ok)
	}
	if _, ok := clusterGaugeValue(t, "inngest_statestore_repl_byte_budget_used_bytes", nil); !ok {
		t.Fatalf("missing inngest_statestore_repl_byte_budget_used_bytes")
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_lease_min_remaining_ms", nil); !ok || got <= 0 {
		t.Fatalf("inngest_statestore_lease_min_remaining_ms = (%d, %v), want > 0", got, ok)
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_wal_halted", nil); !ok || got != 0 {
		t.Fatalf("inngest_statestore_wal_halted = (%d, %v), want 0", got, ok)
	}
	if _, ok := clusterGaugeValue(t, "inngest_statestore_wal_autosync_shards", nil); !ok {
		t.Fatalf("missing inngest_statestore_wal_autosync_shards")
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_cold_halted", nil); !ok || got != 0 {
		t.Fatalf("inngest_statestore_cold_halted = (%d, %v), want 0", got, ok)
	}
	if _, ok := clusterGaugeValue(t, "inngest_statestore_transport_handler_slots_in_use", map[string]string{"lane": "coord"}); !ok {
		t.Fatalf("missing inngest_statestore_transport_handler_slots_in_use{lane=coord}")
	}
	if _, ok := clusterGaugeValue(t, "inngest_statestore_transport_bulk_recv_bytes", nil); !ok {
		t.Fatalf("missing inngest_statestore_transport_bulk_recv_bytes")
	}
	if _, ok := clusterGaugeValue(t, "inngest_statestore_transport_bulk_recv_limit_bytes", nil); !ok {
		t.Fatalf("missing inngest_statestore_transport_bulk_recv_limit_bytes")
	}
	if _, ok := clusterGaugeValue(t, "inngest_statestore_kv_pebble_write_stalls_active", nil); !ok {
		t.Fatalf("missing inngest_statestore_kv_pebble_write_stalls_active")
	}
	if _, ok := clusterGaugeValue(t, "inngest_statestore_idem_overlay_items", nil); !ok {
		t.Fatalf("missing inngest_statestore_idem_overlay_items")
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_wal_reclaims_total", map[string]string{"result": "ok"}); got <= beforeReclaimsOK {
		t.Fatalf("inngest_statestore_wal_reclaims_total{result=ok} = %d, want > %d", got, beforeReclaimsOK)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_reconcile_total", map[string]string{"result": "ok"}); got <= beforeReconcileOK {
		t.Fatalf("inngest_statestore_reconcile_total{result=ok} = %d, want > %d", got, beforeReconcileOK)
	}

	assertLowCardinalityTags(t)

	// Shutdown flush must zero live gauges cleanly.
	n1.FlushMetrics(ctx, false)
	for _, g := range []string{
		"inngest_statestore_repl_byte_budget_limit_bytes",
		"inngest_statestore_lease_min_remaining_ms",
		"inngest_statestore_wal_halted",
		"inngest_statestore_cold_halted",
	} {
		if got, ok := clusterGaugeValue(t, g, nil); !ok || got != 0 {
			t.Fatalf("shutdown gauge %s = (%d, %v), want 0", g, got, ok)
		}
	}
	for _, vol := range []string{"wal", "data"} {
		for _, g := range []string{
			"inngest_statestore_disk_free_bytes",
			"inngest_statestore_disk_total_bytes",
			"inngest_statestore_disk_full",
		} {
			if got, ok := clusterGaugeValue(t, g, map[string]string{"volume": vol}); !ok || got != 0 {
				t.Fatalf("shutdown gauge %s{volume=%s} = (%d, %v), want 0", g, vol, got, ok)
			}
		}
	}
	for _, kind := range []string{"run", "idem", "kv", "queue"} {
		if got, ok := clusterGaugeValue(t, "inngest_statestore_shards_apply_stalled", map[string]string{"shard_kind": kind}); !ok || got != 0 {
			t.Fatalf("shutdown gauge inngest_statestore_shards_apply_stalled{shard_kind=%s} = (%d, %v), want 0", kind, got, ok)
		}
	}
}

type failingCatchupTransport struct {
	inner        RPCTransport
	clk          sys.Clock
	failAttempts atomic.Int64

	mu           sync.Mutex
	attemptMonos []time.Duration
	attemptCh    chan time.Duration
}

func (f *failingCatchupTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID == MsgCatchupStartReq {
		now := f.clk.MonoNow()
		f.mu.Lock()
		f.attemptMonos = append(f.attemptMonos, now)
		f.mu.Unlock()
		select {
		case f.attemptCh <- now:
		default:
		}
		if f.failAttempts.Add(-1) >= 0 {
			return 0, nil, errors.New("injected catchup start failure")
		}
	}
	return f.inner.Call(ctx, addr, msgID, payload)
}

func (f *failingCatchupTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	if msgID == MsgCatchupStartReq {
		now := f.clk.MonoNow()
		f.mu.Lock()
		f.attemptMonos = append(f.attemptMonos, now)
		f.mu.Unlock()
		select {
		case f.attemptCh <- now:
		default:
		}
		if f.failAttempts.Add(-1) >= 0 {
			return 0, nil, errors.New("injected catchup start failure")
		}
	}
	return f.inner.CallBulk(ctx, addr, msgID, payload)
}

type backoffObserveClock struct {
	*sim.SimClock
	onAfterFunc func(d time.Duration)
}

func (c *backoffObserveClock) AfterFunc(d time.Duration, fn func()) sys.Timer {
	t := c.SimClock.AfterFunc(d, fn)
	if c.onAfterFunc != nil {
		c.onAfterFunc(d)
	}
	return t
}

func TestObservabilityHardening_CatchupBackoffAndWarnRecovery(t *testing.T) {
	// Verify jitter behavior: deterministic on SimClock, equal jitter [backoff/2, backoff) on RealClock.
	simClk := sim.NewSimClock(time.UnixMilli(1700000000000))
	if got := jitteredCatchupRetryBackoff(simClk, 500*time.Millisecond); got != 500*time.Millisecond {
		t.Fatalf("SimClock backoff = %v, want 500ms", got)
	}
	realClk := sys.NewRealClock()
	seen := make(map[time.Duration]struct{})
	for range 32 {
		d := jitteredCatchupRetryBackoff(realClk, time.Second)
		if d < 500*time.Millisecond || d >= time.Second {
			t.Fatalf("RealClock jittered backoff %v out of [500ms, 1s)", d)
		}
		seen[d] = struct{}{}
	}
	if len(seen) <= 1 {
		t.Fatalf("expected RealClock jitter to vary across calls, got %v", seen)
	}

	logs := installTestLogCapture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.UnixMilli(1700000000000))
	coord := NewMemCoordinator(clk)
	memTr := NewMemTransport(clk)

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1", AZ: "az-a", BootID: "n1-b1", Voter: true},
			{ID: "n2", Addr: "n2", AZ: "az-b", BootID: "n2-b1", Voter: false},
		},
		RF:           2,
		NumRunShards: 1,
	})
	if err != nil {
		t.Fatalf("CmdInit: %v", err)
	}
	var sr ShardRow
	for _, s := range tbl.Shards {
		if s.Kind == ShardKindRun {
			sr = s
			break
		}
	}
	if sr.ShardID == 0 {
		t.Fatalf("expected a run shard in table")
	}
	if sr.Primary != "n1" {
		tbl, err = coord.Propose(ctx, Command{
			Type:          CmdElectPrimary,
			ShardID:       sr.ShardID,
			ExpectedEpoch: sr.Epoch,
			ExpectedTerm:  sr.Term,
			NodeID:        "n1",
			NewInSync:     []string{"n1"},
		})
		if err != nil {
			t.Fatalf("elect n1: %v", err)
		}
	} else {
		// Shrink n2 out of InSync so n2 must run catchup from n1.
		tbl, err = coord.Propose(ctx, Command{
			Type:           CmdShrinkInSync,
			ShardID:        sr.ShardID,
			ExpectedEpoch:  sr.Epoch,
			ExpectedTerm:   sr.Term,
			ProposerNodeID: "n1",
			ProposerBootID: "n1-b1",
			NodeID:         "n2",
		})
		if err != nil {
			t.Fatalf("shrink n2: %v", err)
		}
	}
	sr, _ = tbl.Shard(sr.ShardID)

	var seedSeq atomic.Uint64
	seedSeq.Store(4242)
	nextFS := func() *sim.SimFS {
		return sim.NewSimFS(sim.NewRand(seedSeq.Add(1)))
	}
	makeFSFactory := func() ShardFSFactory {
		return func(_ uint32, _ ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
			return nextFS(), nil, nextFS(), nil
		}
	}

	n1, err := NewNode(NodeConfig{
		NodeID:           "n1",
		Addr:             "n1",
		BootID:           "n1-b1",
		RF:               2,
		WALFS:            nextFS(),
		ShardFSFactory:   makeFSFactory(),
		Clock:            clk,
		Coordinator:      coord,
		Transport:        memTr,
		KeyTTL:           time.Hour,
		RunMaintInterval: -1,
		EngineOpts:       testSmallEngineOpts(),
	})
	if err != nil {
		t.Fatalf("NewNode(n1): %v", err)
	}
	memTr.Register("n1", n1.HandleRPC)
	defer func() { _ = n1.Close() }()

	// Open primary n1 with a fresh lease so it can serve catchup once n2's fault clears.
	if _, err := n1.SendReport(ctx); err != nil {
		t.Fatalf("n1.SendReport: %v", err)
	}
	if !n1.Replica(sr.ShardID).IsOpen() {
		t.Fatalf("expected n1 primary shard %d to be open", sr.ShardID)
	}

	// Wrap n2's transport to fail the first 7 MsgCatchupStartReq attempts, then succeed on the 8th.
	const injectedFailures = 7
	tr2 := &failingCatchupTransport{
		inner:     memTr,
		clk:       clk,
		attemptCh: make(chan time.Duration, 32),
	}
	tr2.failAttempts.Store(injectedFailures)

	beforeRetries, _ := clusterMetricValue(t, "inngest_statestore_catchup_retries_total", map[string]string{"shard_kind": "run"})

	var (
		backoffArmedMu sync.Mutex
		n2MS           *mountedShard
		armedCount     uint64
		backoffCh      = make(chan time.Duration, 32)
	)
	n2Clk := &backoffObserveClock{
		SimClock: clk,
		onAfterFunc: func(d time.Duration) {
			backoffArmedMu.Lock()
			ms := n2MS
			backoffArmedMu.Unlock()
			if ms == nil {
				return
			}
			cur := ms.catchupAttempts.Load()
			backoffArmedMu.Lock()
			if cur > armedCount {
				armedCount = cur
				backoffArmedMu.Unlock()
				select {
				case backoffCh <- d:
				default:
				}
				return
			}
			backoffArmedMu.Unlock()
		},
	}

	n2, err := NewNode(NodeConfig{
		NodeID:           "n2",
		Addr:             "n2",
		BootID:           "n2-b1",
		RF:               2,
		WALFS:            nextFS(),
		ShardFSFactory:   makeFSFactory(),
		Clock:            n2Clk,
		Coordinator:      coord,
		Transport:        tr2,
		KeyTTL:           time.Hour,
		RunMaintInterval: -1,
		EngineOpts:       testSmallEngineOpts(),
	})
	if err != nil {
		t.Fatalf("NewNode(n2): %v", err)
	}
	n2.mu.RLock()
	ms2 := n2.replicas[sr.ShardID]
	n2.mu.RUnlock()
	backoffArmedMu.Lock()
	n2MS = ms2
	backoffArmedMu.Unlock()
	memTr.Register("n2", n2.HandleRPC)
	defer func() { _ = n2.Close() }()
	// start catchup after registration so n2 can receive batches from n1.
	if err := n2.ReconcileTable(ctx, coord.Table()); err != nil {
		t.Fatalf("n2.ReconcileTable: %v", err)
	}

	// Expected exponential backoff sequence under SimClock:
	// 100ms, 200ms, 400ms, 800ms, 1600ms, 3200ms, 5000ms (capped at 5s!).
	expectedDelays := []time.Duration{
		100 * time.Millisecond,
		200 * time.Millisecond,
		400 * time.Millisecond,
		800 * time.Millisecond,
		1600 * time.Millisecond,
		3200 * time.Millisecond,
		5000 * time.Millisecond,
	}

	waitAttempt := func(idx int) time.Duration {
		t.Helper()
		select {
		case mono := <-tr2.attemptCh:
			return mono
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for catchup attempt %d", idx)
			return 0
		}
	}

	prevMono := waitAttempt(1)
	for i, wantDelay := range expectedDelays {
		// advancing the clock before the timer starts delays the next retry.
		select {
		case gotArmed := <-backoffCh:
			if gotArmed != wantDelay {
				t.Fatalf("armed sleepClock backoff after attempt %d = %v, want %v", i+1, gotArmed, wantDelay)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for backoff timer after attempt %d", i+1)
		}
		// Advance clock just shy of wantDelay first and ensure no premature retry fires!
		justShort := wantDelay - 10*time.Millisecond
		clk.Advance(justShort)
		time.Sleep(5 * time.Millisecond)
		select {
		case early := <-tr2.attemptCh:
			t.Fatalf("attempt %d fired prematurely after %v (want >= %v)", i+2, early-prevMono, wantDelay)
		default:
		}
		// Keep n1's primary lease valid while SimClock advances across multi-second backoffs.
		if _, err := n1.SendReport(ctx); err != nil {
			t.Fatalf("n1.SendReport during backoff: %v", err)
		}
		// Advance the remaining 10ms to fire the scheduled retry timer.
		clk.Advance(10 * time.Millisecond)
		nextMono := waitAttempt(i + 2)
		if gotDelay := nextMono - prevMono; gotDelay != wantDelay {
			t.Fatalf("backoff before attempt %d = %v, want %v", i+2, gotDelay, wantDelay)
		}
		prevMono = nextMono
	}

	// Attempt 8 is now in flight and unblocked; wait for catchup recovery log.
	recoverDeadline := time.Now().Add(5 * time.Second)
	for logs.Count(slog.LevelInfo, "cluster: shard catchup recovered") == 0 {
		if time.Now().After(recoverDeadline) {
			t.Fatalf("timed out waiting for catchup recovery log; records=%+v", logs.Snapshot())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Verify CatchupAttempts == 7, metric incremented by 7, and slog.Warn emitted (rate-limited).
	sd, ok := n2.ShardDebug(sr.ShardID)
	if !ok {
		t.Fatalf("ShardDebug(%d) on n2 not found", sr.ShardID)
	}
	if sd.CatchupAttempts != injectedFailures {
		t.Fatalf("ShardDebug.CatchupAttempts = %d, want %d", sd.CatchupAttempts, injectedFailures)
	}
	if sd.CatchupConsecutiveErrs != 0 {
		t.Fatalf("ShardDebug.CatchupConsecutiveErrs after recovery = %d, want 0", sd.CatchupConsecutiveErrs)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_catchup_retries_total", map[string]string{"shard_kind": "run"}); got-beforeRetries < injectedFailures {
		t.Fatalf("catchup_retries_total delta = %d, want >= %d", got-beforeRetries, injectedFailures)
	}
	warnCount := logs.Count(slog.LevelWarn, "cluster: shard catchup failed, retrying")
	if warnCount < 2 || warnCount >= injectedFailures {
		t.Fatalf("expected rate-limited catchup warnings in [2, %d), got %d (records=%+v)", injectedFailures, warnCount, logs.Snapshot())
	}
}

func TestObservabilityHardening_ColdHistogramsAndErrorCounters(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.UnixMilli(1700000000000))
	coord := NewMemCoordinator(clk)

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "n1", AZ: "az-a", BootID: "n1-b1", Voter: true},
		},
		RF:           1,
		NumRunShards: 1,
	})
	if err != nil {
		t.Fatalf("CmdInit: %v", err)
	}
	var runSID uint32
	for _, s := range tbl.Shards {
		if s.Kind == ShardKindRun {
			runSID = s.ShardID
			break
		}
	}
	if runSID == 0 {
		t.Fatalf("expected a run shard in table")
	}

	coldFS := sim.NewSimFS(sim.NewRand(7777))
	n, err := NewNode(NodeConfig{
		NodeID: "n1",
		Addr:   "n1",
		BootID: "n1-b1",
		RF:     1,
		WALFS:  sim.NewSimFS(sim.NewRand(7778)),
		ShardFSFactory: func(_ uint32, _ ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
			return coldFS, nil, sim.NewSimFS(sim.NewRand(7779)), nil
		},
		Clock:            clk,
		Coordinator:      coord,
		KeyTTL:           24 * time.Hour,
		RunFlushAge:      time.Second,
		RunMaintInterval: -1,
		EngineOpts:       testSmallEngineOpts(),
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = n.Close() }()

	if _, err := n.SendReport(ctx); err != nil {
		t.Fatalf("SendReport: %v", err)
	}
	eng := n.Engine(runSID)
	if eng == nil {
		t.Fatalf("expected run engine for shard %d", runSID)
	}

	makeRunID := func(i int) ulid.ULID {
		var ent [16]byte
		copy(ent[:], fmt.Sprintf("coldobs-%08d", i))
		return ulid.MustNew(uint64(clk.NowMS()+int64(i)), bytes.NewReader(ent[:]))
	}
	createRun := func(id ulid.ULID, payloadSize int) {
		t.Helper()
		payload := bytes.Repeat([]byte("x"), payloadSize)
		_, err := eng.CreateRecord(ctx, record.CreateRecordReq{
			ID:     id,
			Meta:   record.RecordMeta{Body: []byte(`{"ok":true}`)},
			Events: [][]byte{payload},
		})
		if err != nil {
			t.Fatalf("CreateRecord(%s): %v", id, err)
		}
	}

	// Capture metric baselines before exercising cold read/flush/defrag.
	beforeReadOKHist, _ := clusterHistCount(t, "inngest_statestore_cold_read_duration", map[string]string{"result": "ok"})
	beforeReadErrHist, _ := clusterHistCount(t, "inngest_statestore_cold_read_duration", map[string]string{"result": "err"})
	beforeFlushHist, _ := clusterHistCount(t, "inngest_statestore_cold_flush_duration", nil)
	beforeDefragHist, _ := clusterHistCount(t, "inngest_statestore_cold_defrag_duration", nil)
	beforeReadOKCnt, _ := clusterMetricValue(t, "inngest_statestore_cold_reads_total", map[string]string{"result": "ok"})
	beforeReadErrCnt, _ := clusterMetricValue(t, "inngest_statestore_cold_reads_total", map[string]string{"result": "err"})
	beforeFlushOKCnt, _ := clusterMetricValue(t, "inngest_statestore_cold_flushes_total", map[string]string{"result": "ok"})
	beforeFlushErrCnt, _ := clusterMetricValue(t, "inngest_statestore_cold_flushes_total", map[string]string{"result": "err"})
	beforeDefragOKCnt, _ := clusterMetricValue(t, "inngest_statestore_cold_defrags_total", map[string]string{"result": "ok"})
	other := map[string]string{"reason": "other"}
	beforeRunBytes, _ := clusterMetricValue(t, "inngest_statestore_cold_run_flush_bytes_total", other)
	beforeDeletes, _ := clusterMetricValue(t, "inngest_statestore_run_age_at_delete_total", nil)
	beforeRecycled, _ := clusterMetricValue(t, "inngest_statestore_cold_defrag_recycled_bytes_total", nil)
	beforeCopied, _ := clusterMetricValue(t, "inngest_statestore_cold_defrag_copied_bytes_total", nil)

	// 1. Write enough runs and flush them to cold to seal at least one cold block (BlockSize = 4 MiB)
	// so DefragStep can defragment a sealed block with dead bytes.
	var flushedIDs []ulid.ULID
	const numRuns = 40
	const payloadBytes = 128 << 10 // 128 KiB each -> ~5 MiB total (> 4 MiB cold block)
	for i := range numRuns {
		id := makeRunID(i)
		createRun(id, payloadBytes)
		flushedIDs = append(flushedIDs, id)
		clk.Advance(2 * time.Second)
		if _, err := n.SendReport(ctx); err != nil {
			t.Fatalf("SendReport(%d): %v", i, err)
		}
		if err := eng.FlushRun(id); err != nil {
			t.Fatalf("FlushRun(%s): %v", id, err)
		}
	}

	// Trigger a cold read OK on a flushed run.
	if _, err := eng.LoadSections(ctx, flushedIDs[0], record.SectionEvents); err != nil {
		t.Fatalf("LoadSections(cold ok): %v", err)
	}

	// Delete most runs in the sealed block so it becomes eligible for defragmentation.
	for i := 1; i < numRuns-4; i++ {
		if err := eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: flushedIDs[i]}); err != nil {
			t.Fatalf("DeleteRecord(%s): %v", flushedIDs[i], err)
		}
	}
	checkGauges := func(open bool) {
		t.Helper()
		n.FlushMetrics(ctx, open)
		var st cold.StoreStats
		if open {
			st = eng.ColdStats()
		}
		for metric, want := range map[string]int64{
			"cold_live_bytes":                     st.LiveBytes,
			"cold_nonlive_bytes":                  st.NonliveBytes,
			"cold_defrag_eligible_blocks":         st.DefragEligibleBlocks,
			"cold_defrag_zero_live_blocks":        st.DefragZeroLiveBlocks,
			"cold_defrag_eligible_nonlive_bytes":  st.DefragEligibleNonliveBytes,
			"cold_defrag_oldest_eligible_seconds": st.DefragOldestEligibleSeconds,
		} {
			if got, ok := clusterGaugeValue(t, "inngest_statestore_"+metric, nil); !ok || got != want {
				t.Fatalf("%s = (%d, %t), want %d", metric, got, ok, want)
			}
		}
	}
	checkGauges(true)
	if sd, ok := n.ShardDebug(runSID); !ok || sd.ColdDefragEligibleBlocks == 0 || sd.ColdLiveBytes == 0 ||
		sd.ColdDefragEligibleNonliveBytes == 0 || sd.ColdDefragOldestEligibleSeconds == 0 {
		t.Fatalf("missing cold backlog in shard debug %+v", sd)
	}
	defragRes, err := eng.DefragStep()
	if err != nil {
		t.Fatalf("DefragStep: %v", err)
	}
	if defragRes.BlockID == 0 && defragRes.RecordsRelocated == 0 && defragRes.RecordsDropped == 0 {
		t.Fatalf("expected DefragStep to process a sealed block, got %+v", defragRes)
	}

	checkGauges(true)

	afterReadOKHist, _ := clusterHistCount(t, "inngest_statestore_cold_read_duration", map[string]string{"result": "ok"})
	afterFlushHist, _ := clusterHistCount(t, "inngest_statestore_cold_flush_duration", nil)
	afterDefragHist, _ := clusterHistCount(t, "inngest_statestore_cold_defrag_duration", nil)
	afterReadOKCnt, _ := clusterMetricValue(t, "inngest_statestore_cold_reads_total", map[string]string{"result": "ok"})
	afterFlushOKCnt, _ := clusterMetricValue(t, "inngest_statestore_cold_flushes_total", map[string]string{"result": "ok"})
	afterDefragOKCnt, _ := clusterMetricValue(t, "inngest_statestore_cold_defrags_total", map[string]string{"result": "ok"})

	if afterReadOKHist <= beforeReadOKHist {
		t.Fatalf("cold_read_duration{result=ok} count = %d, want > %d", afterReadOKHist, beforeReadOKHist)
	}
	if afterFlushHist <= beforeFlushHist {
		t.Fatalf("cold_flush_duration count = %d, want > %d", afterFlushHist, beforeFlushHist)
	}
	if afterDefragHist <= beforeDefragHist {
		t.Fatalf("cold_defrag_duration count = %d, want > %d", afterDefragHist, beforeDefragHist)
	}
	if afterReadOKCnt <= beforeReadOKCnt {
		t.Fatalf("cold_reads_total{result=ok} = %d, want > %d", afterReadOKCnt, beforeReadOKCnt)
	}
	if afterFlushOKCnt <= beforeFlushOKCnt {
		t.Fatalf("cold_flushes_total{result=ok} = %d, want > %d", afterFlushOKCnt, beforeFlushOKCnt)
	}
	if afterDefragOKCnt <= beforeDefragOKCnt {
		t.Fatalf("cold_defrags_total{result=ok} = %d, want > %d", afterDefragOKCnt, beforeDefragOKCnt)
	}

	// Second flush with zero new operations must NOT double-count any counter or histogram.
	n.FlushMetrics(ctx, true)
	if got, _ := clusterHistCount(t, "inngest_statestore_cold_read_duration", map[string]string{"result": "ok"}); got != afterReadOKHist {
		t.Fatalf("cold_read_duration{result=ok} double-counted: %d != %d", got, afterReadOKHist)
	}
	if got, _ := clusterHistCount(t, "inngest_statestore_cold_flush_duration", nil); got != afterFlushHist {
		t.Fatalf("cold_flush_duration double-counted: %d != %d", got, afterFlushHist)
	}
	if got, _ := clusterHistCount(t, "inngest_statestore_cold_defrag_duration", nil); got != afterDefragHist {
		t.Fatalf("cold_defrag_duration double-counted: %d != %d", got, afterDefragHist)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_cold_reads_total", map[string]string{"result": "ok"}); got != afterReadOKCnt {
		t.Fatalf("cold_reads_total{result=ok} double-counted: %d != %d", got, afterReadOKCnt)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_cold_flushes_total", map[string]string{"result": "ok"}); got != afterFlushOKCnt {
		t.Fatalf("cold_flushes_total{result=ok} double-counted: %d != %d", got, afterFlushOKCnt)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_cold_defrags_total", map[string]string{"result": "ok"}); got != afterDefragOKCnt {
		t.Fatalf("cold_defrags_total{result=ok} double-counted: %d != %d", got, afterDefragOKCnt)
	}

	if got, _ := clusterMetricValue(t, "inngest_statestore_cold_run_flush_bytes_total", other); got-beforeRunBytes != int64(eng.ColdFlushBytes().Other) || got == beforeRunBytes {
		t.Fatalf("run flush bytes delta = %d, want %d", got-beforeRunBytes, eng.ColdFlushBytes().Other)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_run_age_at_delete_total", nil); got-beforeDeletes != numRuns-5 {
		t.Fatalf("run age count delta = %d, want %d", got-beforeDeletes, numRuns-5)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_cold_defrag_recycled_bytes_total", nil); got-beforeRecycled != cold.BlockSize {
		t.Fatalf("recycled bytes delta = %d, want %d", got-beforeRecycled, cold.BlockSize)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_cold_defrag_copied_bytes_total", nil); got-beforeCopied != defragRes.BytesCopied || got == beforeCopied {
		t.Fatalf("copied bytes delta = %d, want %d", got-beforeCopied, defragRes.BytesCopied)
	}
	checkGauges(false)

	// 2. Inject a read error on coldFS and trigger a cold read error.
	coldFS.InjectReadError(sim.ErrInjectedIO, 1)
	if _, err := eng.LoadSections(ctx, flushedIDs[0], record.SectionEvents); err == nil {
		t.Fatalf("expected cold read error after InjectReadError")
	}

	// 3. Inject permanent sync error and trigger a cold flush write error + cold halt.
	hotID := makeRunID(1000)
	createRun(hotID, 4096)
	clk.Advance(2 * time.Second)
	if _, err := n.SendReport(ctx); err != nil {
		t.Fatalf("SendReport(before halt): %v", err)
	}
	coldFS.InjectPermanentSyncError(sim.ErrInjectedIO)
	if err := eng.FlushRun(hotID); !errors.Is(err, cold.ErrColdHalted) {
		t.Fatalf("expected ErrColdHalted on FlushRun after permanent sync fault, got %v", err)
	}

	// Flush metrics and verify result="err" counters, cold_read_duration{result="err"}, and cold_halted=1.
	n.FlushMetrics(ctx, true)

	afterReadErrCnt, _ := clusterMetricValue(t, "inngest_statestore_cold_reads_total", map[string]string{"result": "err"})
	afterReadErrHist, _ := clusterHistCount(t, "inngest_statestore_cold_read_duration", map[string]string{"result": "err"})
	afterFlushErrCnt, _ := clusterMetricValue(t, "inngest_statestore_cold_flushes_total", map[string]string{"result": "err"})

	if afterReadErrCnt <= beforeReadErrCnt {
		t.Fatalf("cold_reads_total{result=err} = %d, want > %d", afterReadErrCnt, beforeReadErrCnt)
	}
	if afterReadErrHist <= beforeReadErrHist {
		t.Fatalf("cold_read_duration{result=err} count = %d, want > %d", afterReadErrHist, beforeReadErrHist)
	}
	if afterFlushErrCnt <= beforeFlushErrCnt {
		t.Fatalf("cold_flushes_total{result=err} = %d, want > %d", afterFlushErrCnt, beforeFlushErrCnt)
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_cold_halted", nil); !ok || got != 1 {
		t.Fatalf("inngest_statestore_cold_halted = (%d, %v), want 1", got, ok)
	}
	if got, ok := clusterGaugeValue(t, "inngest_statestore_node_degraded", nil); !ok || got != 1 {
		t.Fatalf("inngest_statestore_node_degraded = (%d, %v), want 1 when cold halted", got, ok)
	}

	// Verify ShardDebug surfaces cold halt & error counters.
	sd, ok := n.ShardDebug(runSID)
	if !ok {
		t.Fatalf("ShardDebug(%d) not found", runSID)
	}
	if !sd.ColdHalted || sd.ColdHaltErr == "" || sd.ColdReadErrors == 0 || sd.ColdWriteErrors == 0 {
		t.Fatalf("expected ColdHalted/ColdReadErrors/ColdWriteErrors in ShardDebug, got %+v", sd)
	}

	// Another FlushMetrics must not double-count any error counters or histograms.
	n.FlushMetrics(ctx, true)
	if got, _ := clusterMetricValue(t, "inngest_statestore_cold_reads_total", map[string]string{"result": "err"}); got != afterReadErrCnt {
		t.Fatalf("cold_reads_total{result=err} double-counted: %d != %d", got, afterReadErrCnt)
	}
	if got, _ := clusterHistCount(t, "inngest_statestore_cold_read_duration", map[string]string{"result": "err"}); got != afterReadErrHist {
		t.Fatalf("cold_read_duration{result=err} double-counted: %d != %d", got, afterReadErrHist)
	}
	if got, _ := clusterMetricValue(t, "inngest_statestore_cold_flushes_total", map[string]string{"result": "err"}); got != afterFlushErrCnt {
		t.Fatalf("cold_flushes_total{result=err} double-counted: %d != %d", got, afterFlushErrCnt)
	}
}

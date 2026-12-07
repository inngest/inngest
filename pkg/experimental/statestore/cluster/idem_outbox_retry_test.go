package cluster

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

type captureSlogHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *captureSlogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureSlogHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r.Clone())
	h.mu.Unlock()
	return nil
}

func (h *captureSlogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureSlogHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureSlogHandler) countMatching(level slog.Level, substr string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	var n int
	for _, r := range h.records {
		if r.Level == level && strings.Contains(r.Message, substr) {
			n++
		}
	}
	return n
}

func captureDefaultSlog(t *testing.T) *captureSlogHandler {
	t.Helper()
	h := &captureSlogHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() {
		slog.SetDefault(prev)
	})
	return h
}

// refreshableTestCoord wraps a MemCoordinator so Table() stays on a cached
// snapshot until RefreshTable is called (mirroring RemoteCoordinator).
type refreshableTestCoord struct {
	*MemCoordinator
	mu           sync.Mutex
	cached       *Table
	latest       *Table
	refreshCount atomic.Int64
}

func (c *refreshableTestCoord) Table() *Table {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cached
}

func (c *refreshableTestCoord) setLatest(tbl *Table) {
	c.mu.Lock()
	c.latest = tbl
	c.mu.Unlock()
}

func (c *refreshableTestCoord) RefreshTable(context.Context) (*Table, error) {
	c.refreshCount.Add(1)
	c.mu.Lock()
	if c.latest != nil {
		c.cached = c.latest
	}
	tbl := c.cached
	c.mu.Unlock()
	return tbl, nil
}

type funcTransport struct {
	fn func(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error)
}

func (f *funcTransport) Call(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	return f.fn(ctx, addr, msgID, payload)
}

func (f *funcTransport) CallBulk(ctx context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
	return f.fn(ctx, addr, msgID, payload)
}

func TestIdemOutboxRetryWindowBounds(t *testing.T) {
	rng := sim.NewRand(4242)
	for i := range 64 {
		runID := rng.NewULID(uint64(1_760_000_000_000 + i))
		backoff := defaultIdemTombstoneInitialBackoff
		var total time.Duration
		for attempt := range defaultIdemTombstoneAttempts - 1 {
			delay := idemTombstoneRetryDelay(backoff, runID, attempt)
			if delay <= 0 || delay > backoff {
				t.Fatalf("attempt %d: delay=%v outside (0, %v]", attempt, delay, backoff)
			}
			// Verify determinism.
			if again := idemTombstoneRetryDelay(backoff, runID, attempt); again != delay {
				t.Fatalf("non-deterministic retry delay: %v vs %v", delay, again)
			}
			total += delay
			backoff = min(backoff*2, defaultIdemTombstoneMaxBackoff)
		}
		if total < 20*time.Second || total > 28*time.Second {
			t.Fatalf("run %d total retry window = %v, want within [20s, 28s]", i, total)
		}
	}
}

// TestIdemOutboxRetrySurvivesTenSecondFailover verifies that tombstone delivery
// survives a ~10s Idem shard failover (returning ErrNotPrimary / peer unavailable
// on the old primary until RefreshTable discovers the new primary), succeeds
// with zero error logs, and completes in milliseconds under SimClock.
func TestIdemOutboxRetrySurvivesTenSecondFailover(t *testing.T) {
	logs := captureDefaultSlog(t)
	clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
	rng := sim.NewRand(9001)

	baseTbl, err := NewTable().Apply(Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "addr-1", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "addr-2", AZ: "az-b", BootID: "b2"},
		},
		RF:            2,
		NumRunShards:  1,
		NumIdemShards: 1,
	})
	if err != nil {
		t.Fatalf("init table: %v", err)
	}
	idemShardID := baseTbl.IdemShardIDs[0]
	oldPrimary := baseTbl.Shards[idemShardID].Primary
	newPrimary := "n2"
	if oldPrimary == "n2" {
		newPrimary = "n1"
	}
	newPrimaryAddr := baseTbl.Nodes[newPrimary].Addr

	failoverTbl := baseTbl.Clone()
	failoverTbl.Version++
	row := failoverTbl.Shards[idemShardID]
	row.Primary = newPrimary
	row.Term++
	failoverTbl.Shards[idemShardID] = row

	memCoord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "addr-1",
	})
	coord := &refreshableTestCoord{
		MemCoordinator: memCoord,
		cached:         baseTbl,
		latest:         baseTbl,
	}

	var (
		deliveredOnNew atomic.Bool
		oldAttempts    atomic.Int64
		newAttempts    atomic.Int64
	)
	tr := &funcTransport{
		fn: func(_ context.Context, addr string, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID != MsgIdemTombstoneReq {
				return 0, nil, fmt.Errorf("unexpected msgID %d", msgID)
			}
			req, decErr := DecodeIdemTombstoneReq(payload)
			if decErr != nil {
				return 0, nil, decErr
			}
			if addr == newPrimaryAddr {
				newAttempts.Add(1)
				deliveredOnNew.Store(true)
				return MsgIdemTombstoneResp, EncodeIdemTombstoneResp(IdemTombstoneRespMsg{
					ShardID: req.ShardID,
					OK:      true,
				}), nil
			}
			oldAttempts.Add(1)
			return MsgIdemTombstoneResp, EncodeIdemTombstoneResp(IdemTombstoneRespMsg{
				ShardID: req.ShardID,
				OK:      false,
				ErrMsg:  ErrNotPrimary.Error(),
			}), nil
		},
	}

	n, err := NewNode(NodeConfig{
		NodeID:      "n1",
		Addr:        "addr-1",
		InMemory:    true,
		Clock:       clk,
		Coordinator: coord,
		Transport:   tr,
		KeyTTL:      24 * time.Hour,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxRuns(64),
		},
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = n.Close() }()

	info := engine.DeletedTombstoneInfo{
		RunID:       rng.NewULID(uint64(clk.NowMS())),
		GlobalKey:   statestore.GlobalKeyRef{Namespace: "acct", Key: "failover-10s-key"},
		ExpiresAtMS: clk.NowMS() + int64((24 * time.Hour).Milliseconds()),
	}

	done := make(chan bool, 1)
	go func() {
		done <- n.deliverIdemTombstoneWithRetry(context.Background(), info)
	}()

	// Simulate a 10-second failover window while advancing SimClock in 100ms
	// steps (wall time is only a few milliseconds).
	for step := range 100 {
		clk.Advance(100 * time.Millisecond)
		time.Sleep(time.Millisecond)
		if step == 99 {
			coord.setLatest(failoverTbl)
		}
	}

	// Advance up to another 5s of simulated time so the next retry refreshes
	// the routing table and lands on the new primary.
	var delivered bool
	for range 50 {
		select {
		case delivered = <-done:
		default:
			clk.Advance(100 * time.Millisecond)
			time.Sleep(time.Millisecond)
			continue
		}
		break
	}
	if !delivered {
		t.Fatalf("expected tombstone delivery to succeed after 10s failover (oldAttempts=%d newAttempts=%d refreshes=%d)",
			oldAttempts.Load(), newAttempts.Load(), coord.refreshCount.Load())
	}
	if !deliveredOnNew.Load() {
		t.Fatal("expected tombstone to be acked by the new primary")
	}
	if coord.refreshCount.Load() == 0 {
		t.Fatal("expected ErrNotPrimary to trigger async RefreshTable")
	}
	if oldAttempts.Load() < 5 {
		t.Fatalf("expected multiple retry attempts during 10s failover, got %d", oldAttempts.Load())
	}
	if errLogs := logs.countMatching(slog.LevelError, "idem tombstone delivery failed"); errLogs != 0 {
		t.Fatalf("expected 0 error logs on successful failover recovery, got %d", errLogs)
	}
}

// TestIdemOutboxEndToEndTenSecondOutage checks the full embedded Delete ->
// outbox -> IdemShard path recovers cleanly across a 10s transport outage
// without logging delivery failure.
func TestIdemOutboxEndToEndTenSecondOutage(t *testing.T) {
	logs := captureDefaultSlog(t)
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
	rng := sim.NewRand(9002)

	emb, err := NewEmbedded(ctx, EmbeddedConfig{
		KeyTTL: 24 * time.Hour,
		Clock:  clk,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(8 << 20),
			engine.WithMaxRuns(128),
		},
	})
	if err != nil {
		t.Fatalf("NewEmbedded: %v", err)
	}
	defer func() { _ = emb.Close() }()

	n := emb.Node()
	tr := &idemDownTransport{RPCTransport: n.transport}
	n.transport = tr
	c := emb.Client()

	id := rng.NewULID(uint64(clk.NowMS()))
	if _, err := c.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     id,
		Meta:   statestore.RecordMeta{ID: id, Body: []byte(`{}`)},
		Events: [][]byte{[]byte(`{}`)},
		Keys: statestore.RecordKeys{
			GlobalKey: &statestore.GlobalKeyRef{Namespace: "acct", Key: "e2e-10s-key"},
		},
	}); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}

	tr.down.Store(true)
	if err := c.DeleteRecord(ctx, statestore.DeleteRecordReq{ID: id}); err != nil {
		t.Fatalf("DeleteRecord: %v", err)
	}

	// Keep the Idem shard unreachable for 10 simulated seconds.
	for range 20 {
		clk.Advance(500 * time.Millisecond)
		time.Sleep(time.Millisecond)
	}
	if n.tombstonePending.Load() == 0 {
		t.Fatal("tombstone outbox gave up before 10s outage ended")
	}

	// Restore Idem shard availability and advance simulated time up to 3s.
	tr.down.Store(false)
	for i := 0; i < 30 && n.tombstonePending.Load() > 0; i++ {
		clk.Advance(200 * time.Millisecond)
		time.Sleep(time.Millisecond)
	}
	if p := n.tombstonePending.Load(); p != 0 {
		t.Fatalf("tombstone still pending after outage ended: pending=%d", p)
	}

	res, err := c.LookupKey(ctx, statestore.GlobalKeyRef{Namespace: "acct", Key: "e2e-10s-key"}, nil)
	if err != nil {
		t.Fatalf("LookupKey: %v", err)
	}
	if res.Status != statestore.TTLKeyTombstone {
		t.Fatalf("key status = %v, want TTLKeyTombstone", res.Status)
	}
	if errLogs := logs.countMatching(slog.LevelError, "idem tombstone delivery failed"); errLogs != 0 {
		t.Fatalf("expected 0 error logs after 10s outage recovery, got %d", errLogs)
	}
}

// TestIdemOutboxRetryAbortsImmediatelyOnCancelAndClose verifies that both
// caller ctx cancellation and Node.Close() immediately abort retry backoff
// without hanging or emitting spurious error logs.
func TestIdemOutboxRetryAbortsImmediatelyOnCancelAndClose(t *testing.T) {
	t.Run("ctx_cancel", func(t *testing.T) {
		logs := captureDefaultSlog(t)
		clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
		rng := sim.NewRand(9003)

		emb, err := NewEmbedded(context.Background(), EmbeddedConfig{
			KeyTTL: 24 * time.Hour,
			Clock:  clk,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(4 << 20),
				engine.WithMaxRuns(64),
			},
		})
		if err != nil {
			t.Fatalf("NewEmbedded: %v", err)
		}
		defer func() { _ = emb.Close() }()

		n := emb.Node()
		firstAttempt := make(chan struct{}, 1)
		n.transport = &funcTransport{
			fn: func(_ context.Context, _ string, msgID uint8, _ []byte) (uint8, []byte, error) {
				if msgID == MsgIdemTombstoneReq {
					select {
					case firstAttempt <- struct{}{}:
					default:
					}
					return 0, nil, ErrPeerUnavailable
				}
				return 0, nil, ErrPeerUnavailable
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		info := engine.DeletedTombstoneInfo{
			RunID:       rng.NewULID(uint64(clk.NowMS())),
			GlobalKey:   statestore.GlobalKeyRef{Namespace: "acct", Key: "cancel-key"},
			ExpiresAtMS: clk.NowMS() + int64(time.Hour.Milliseconds()),
		}

		done := make(chan bool, 1)
		go func() {
			done <- n.deliverIdemTombstoneWithRetry(ctx, info)
		}()

		select {
		case <-firstAttempt:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for first tombstone attempt")
		}

		// Cancel while SimClock is completely frozen; retry sleep must abort immediately.
		start := time.Now()
		cancel()
		select {
		case ok := <-done:
			if ok {
				t.Fatal("expected false return on context cancellation")
			}
		case <-time.After(time.Second):
			t.Fatal("deliverIdemTombstoneWithRetry hung after ctx cancellation")
		}
		if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
			t.Fatalf("ctx cancel abort took %v, want immediate abort", elapsed)
		}
		if errLogs := logs.countMatching(slog.LevelError, "idem tombstone delivery failed"); errLogs != 0 {
			t.Fatalf("expected 0 error logs on ctx cancel, got %d", errLogs)
		}
	})

	t.Run("node_close", func(t *testing.T) {
		logs := captureDefaultSlog(t)
		clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
		rng := sim.NewRand(9004)

		emb, err := NewEmbedded(context.Background(), EmbeddedConfig{
			KeyTTL: 24 * time.Hour,
			Clock:  clk,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(4 << 20),
				engine.WithMaxRuns(64),
			},
		})
		if err != nil {
			t.Fatalf("NewEmbedded: %v", err)
		}
		defer func() { _ = emb.Close() }()

		n := emb.Node()
		tr := &idemDownTransport{RPCTransport: n.transport}
		n.transport = tr

		// Enqueue outbox items AND launch a direct caller-context retry so both
		// worker loops and direct callers are mid-sleep on a frozen SimClock.
		id1 := rng.NewULID(uint64(clk.NowMS()))
		if _, err := emb.Client().CreateRecord(context.Background(), statestore.CreateRecordReq{
			ID:     id1,
			Meta:   statestore.RecordMeta{ID: id1, Body: []byte(`{}`)},
			Events: [][]byte{[]byte(`{}`)},
			Keys: statestore.RecordKeys{
				GlobalKey: &statestore.GlobalKeyRef{Namespace: "acct", Key: "close-worker-key"},
			},
		}); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}

		tr.down.Store(true)
		if err := emb.Client().DeleteRecord(context.Background(), statestore.DeleteRecordReq{ID: id1}); err != nil {
			t.Fatalf("DeleteRecord: %v", err)
		}

		directDone := make(chan bool, 1)
		go func() {
			directDone <- n.deliverIdemTombstoneWithRetry(context.Background(), engine.DeletedTombstoneInfo{
				RunID:       rng.NewULID(uint64(clk.NowMS() + 1)),
				GlobalKey:   statestore.GlobalKeyRef{Namespace: "acct", Key: "close-direct-key"},
				ExpiresAtMS: clk.NowMS() + int64(time.Hour.Milliseconds()),
			})
		}()

		// Give goroutines a moment to enter retry sleep on the frozen SimClock.
		time.Sleep(15 * time.Millisecond)

		start := time.Now()
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- n.Close()
		}()

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Node.Close() hung while tombstone retries were sleeping")
		}
		select {
		case ok := <-directDone:
			if ok {
				t.Fatal("expected direct deliverIdemTombstoneWithRetry to return false on Node.Close()")
			}
		case <-time.After(time.Second):
			t.Fatal("direct deliverIdemTombstoneWithRetry with background ctx hung after Node.Close()")
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("Node.Close() took %v, want immediate abort", elapsed)
		}
		if errLogs := logs.countMatching(slog.LevelError, "idem tombstone delivery failed"); errLogs != 0 {
			t.Fatalf("expected 0 error logs on Node.Close(), got %d", errLogs)
		}
	})
}

// TestIdemOutboxPerShardLanesPreventCrossShardStarvation verifies that when one
// Idem shard is stuck retrying across a multi-second failover, tombstones for a
// different healthy Idem shard continue delivering immediately without waiting
// for the failing shard's workers.
func TestIdemOutboxPerShardLanesPreventCrossShardStarvation(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_760_000_000, 0))
	rng := sim.NewRand(9005)

	tbl, err := NewTable().Apply(Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "addr-1", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "addr-2", AZ: "az-b", BootID: "b2"},
		},
		RF:            2,
		NumRunShards:  1,
		NumIdemShards: 2,
	})
	if err != nil {
		t.Fatalf("init table: %v", err)
	}
	failingShardID := tbl.IdemShardIDs[0]
	healthyShardID := tbl.IdemShardIDs[1]

	// Find keys that deterministically route to each Idem shard.
	var failingKeys, healthyKeys []string
	for i := 0; len(failingKeys) < 8 || len(healthyKeys) < 8; i++ {
		k := fmt.Sprintf("key-%d", i)
		row, ok := tbl.RouteIdem("acct", k)
		if !ok {
			t.Fatalf("RouteIdem failed for %s", k)
		}
		if row.ShardID == failingShardID && len(failingKeys) < 8 {
			failingKeys = append(failingKeys, k)
		} else if row.ShardID == healthyShardID && len(healthyKeys) < 8 {
			healthyKeys = append(healthyKeys, k)
		}
	}

	var (
		failingStarted atomic.Int64
		healthyAcked   atomic.Int64
		healthyDone    = make(chan struct{})
	)
	tr := &funcTransport{
		fn: func(_ context.Context, _ string, msgID uint8, payload []byte) (uint8, []byte, error) {
			if msgID != MsgIdemTombstoneReq {
				return 0, nil, fmt.Errorf("unexpected msgID %d", msgID)
			}
			req, decErr := DecodeIdemTombstoneReq(payload)
			if decErr != nil {
				return 0, nil, decErr
			}
			if req.ShardID == failingShardID {
				failingStarted.Add(1)
				return 0, nil, ErrPeerUnavailable
			}
			if healthyAcked.Add(1) == int64(len(healthyKeys)) {
				close(healthyDone)
			}
			return MsgIdemTombstoneResp, EncodeIdemTombstoneResp(IdemTombstoneRespMsg{
				ShardID: req.ShardID,
				OK:      true,
			}), nil
		},
	}

	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "addr-1",
	})
	if _, err := coord.Propose(context.Background(), Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n1", Addr: "addr-1", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "addr-2", AZ: "az-b", BootID: "b2"},
		},
		RF:            2,
		NumRunShards:  1,
		NumIdemShards: 2,
	}); err != nil {
		t.Fatalf("coord init: %v", err)
	}

	n, err := NewNode(NodeConfig{
		NodeID:      "n1",
		Addr:        "addr-1",
		InMemory:    true,
		Clock:       clk,
		Coordinator: coord,
		Transport:   tr,
		KeyTTL:      24 * time.Hour,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxRuns(64),
		},
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = n.Close() }()

	// Saturate the failing shard's workers on a frozen SimClock.
	for i, k := range failingKeys {
		n.enqueueSingleTombstone(engine.DeletedTombstoneInfo{
			RunID:       rng.NewULID(uint64(clk.NowMS() + int64(i))),
			GlobalKey:   statestore.GlobalKeyRef{Namespace: "acct", Key: k},
			ExpiresAtMS: clk.NowMS() + int64(time.Hour.Milliseconds()),
		})
	}
	deadline := time.Now().Add(time.Second)
	for failingStarted.Load() < int64(defaultIdemTombstoneWorkersPerShard) {
		if time.Now().After(deadline) {
			t.Fatalf("expected failing shard workers to start, got %d attempts", failingStarted.Load())
		}
		time.Sleep(time.Millisecond)
	}

	// Now enqueue tombstones for the healthy shard WITHOUT advancing SimClock.
	// If lanes were shared, all workers would be stuck sleeping on failingShardID.
	for i, k := range healthyKeys {
		n.enqueueSingleTombstone(engine.DeletedTombstoneInfo{
			RunID:       rng.NewULID(uint64(clk.NowMS() + 100 + int64(i))),
			GlobalKey:   statestore.GlobalKeyRef{Namespace: "acct", Key: k},
			ExpiresAtMS: clk.NowMS() + int64(time.Hour.Milliseconds()),
		})
	}

	select {
	case <-healthyDone:
	case <-time.After(time.Second):
		t.Fatalf("healthy shard starved by failing shard: acked=%d/%d", healthyAcked.Load(), len(healthyKeys))
	}
}

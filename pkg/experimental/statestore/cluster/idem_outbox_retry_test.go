package cluster

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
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
		GlobalKey:   record.GlobalKeyRef{Namespace: "acct", Key: "failover-10s-key"},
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
	if _, err := c.CreateRecord(ctx, record.CreateRecordReq{
		ID:     id,
		Meta:   record.RecordMeta{ID: id, Body: []byte(`{}`)},
		Events: [][]byte{[]byte(`{}`)},
		Keys: record.RecordKeys{
			GlobalKey: &record.GlobalKeyRef{Namespace: "acct", Key: "e2e-10s-key"},
		},
	}); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}

	tr.down.Store(true)
	if err := c.DeleteRecord(ctx, record.DeleteRecordReq{ID: id}); err != nil {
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

	res, err := c.LookupKey(ctx, record.GlobalKeyRef{Namespace: "acct", Key: "e2e-10s-key"}, nil)
	if err != nil {
		t.Fatalf("LookupKey: %v", err)
	}
	if res.Status != record.TTLKeyTombstone {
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
			GlobalKey:   record.GlobalKeyRef{Namespace: "acct", Key: "cancel-key"},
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
		if _, err := emb.Client().CreateRecord(context.Background(), record.CreateRecordReq{
			ID:     id1,
			Meta:   record.RecordMeta{ID: id1, Body: []byte(`{}`)},
			Events: [][]byte{[]byte(`{}`)},
			Keys: record.RecordKeys{
				GlobalKey: &record.GlobalKeyRef{Namespace: "acct", Key: "close-worker-key"},
			},
		}); err != nil {
			t.Fatalf("CreateRecord: %v", err)
		}

		tr.down.Store(true)
		if err := emb.Client().DeleteRecord(context.Background(), record.DeleteRecordReq{ID: id1}); err != nil {
			t.Fatalf("DeleteRecord: %v", err)
		}

		directDone := make(chan bool, 1)
		go func() {
			directDone <- n.deliverIdemTombstoneWithRetry(context.Background(), engine.DeletedTombstoneInfo{
				RunID:       rng.NewULID(uint64(clk.NowMS() + 1)),
				GlobalKey:   record.GlobalKeyRef{Namespace: "acct", Key: "close-direct-key"},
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

	enqueue := func(item engine.DeletedTombstoneInfo) {
		t.Helper()
		lane := tombstoneLaneForItem(tbl, item)
		require.True(t, n.reserveTombstoneSlot(lane))
		require.True(t, n.enqueueReservedTombstone(tombstoneReservation{lane: lane, item: item}))
	}

	// Saturate the failing shard's workers on a frozen SimClock.
	for i, k := range failingKeys {
		enqueue(engine.DeletedTombstoneInfo{
			RunID:       rng.NewULID(uint64(clk.NowMS() + int64(i))),
			GlobalKey:   record.GlobalKeyRef{Namespace: "acct", Key: k},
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
		enqueue(engine.DeletedTombstoneInfo{
			RunID:       rng.NewULID(uint64(clk.NowMS() + 100 + int64(i))),
			GlobalKey:   record.GlobalKeyRef{Namespace: "acct", Key: k},
			ExpiresAtMS: clk.NowMS() + int64(time.Hour.Milliseconds()),
		})
	}

	select {
	case <-healthyDone:
	case <-time.After(time.Second):
		t.Fatalf("healthy shard starved by failing shard: acked=%d/%d", healthyAcked.Load(), len(healthyKeys))
	}
}

func TestIdemOutboxBackpressure(t *testing.T) {
	ctx := t.Context()
	emb, err := NewEmbedded(ctx, EmbeddedConfig{
		KeyTTL:     24 * time.Hour,
		EngineOpts: []engine.Option{engine.WithArenaBytes(8 << 20), engine.WithMaxRuns(128)},
	})
	require.NoError(t, err)
	defer emb.Close()
	n, c := emb.Node(), emb.Client()
	id := sim.NewRand(9006).NewULID(uint64(n.clock.NowMS()))
	old := record.GlobalKeyRef{Namespace: "acct", Key: "old-key"}
	key := record.GlobalKeyRef{Namespace: "acct", Key: "new-key"}
	for _, k := range []record.GlobalKeyRef{old, key} {
		_, err = c.CreateRecord(ctx, record.CreateRecordReq{
			ID: id, Meta: record.RecordMeta{ID: id, Body: []byte(`{}`)},
			Events: [][]byte{[]byte(`{}`)}, Keys: record.RecordKeys{GlobalKey: &k},
			ReplaceIfExists: true,
		})
		require.NoError(t, err)
	}
	lane := tombstoneLaneForItem(n.currentTable(), engine.DeletedTombstoneInfo{GlobalKey: key})
	// leave room for the new key only.  rejecting the old key must
	// return the first slot and leave the run intact.
	const reserved = defaultIdemTombstoneShardQueue - 1
	for range reserved {
		require.True(t, n.reserveTombstoneSlot(lane))
	}
	require.Equal(t, int64(reserved), n.tombstoneQueueDepth())
	req := record.DeleteRecordReq{ID: id}
	err = c.DeleteRecord(ctx, req)
	overload, ok := shard.IsOverload(err)
	require.True(t, ok, "got %v", err)
	require.Equal(t, shard.OverloadBackpressure, overload.Reason)
	exists, err := c.RecordExists(ctx, id)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, int64(reserved), n.tombstoneSlots[lane].Load())
	require.Equal(t, int64(reserved), n.tombstoneQueueDepth())
	require.Zero(t, n.tombstoneDroppedTotal.Load())
	n.tombstoneSlots[lane].Add(-reserved)
	require.NoError(t, c.DeleteRecord(ctx, req))
	require.NoError(t, n.DrainTombstones(ctx))
	require.Zero(t, n.tombstoneSlots[lane].Load())
	require.Zero(t, n.tombstoneQueueDepth())
	require.Zero(t, n.tombstonePending.Load())
	for _, k := range []record.GlobalKeyRef{old, key} {
		result, err := c.LookupKey(ctx, k, nil)
		require.NoError(t, err)
		require.Equal(t, record.TTLKeyTombstone, result.Status)
	}
}

func TestStuckFenceByteCap(t *testing.T) {
	const giB = uint64(1 << 30)

	cases := []struct {
		name      string
		override  int64
		walDir    string
		diskFree  uint64
		wantBytes int64
	}{
		{
			name:      "no_path_uses_min",
			wantBytes: DefaultStuckFenceEscalateMinBytes,
		},
		{
			name:      "zero_free_clamps_to_min",
			walDir:    "/fake/wal",
			diskFree:  0,
			wantBytes: DefaultStuckFenceEscalateMinBytes,
		},
		{
			name:      "below_min_clamps_to_2GiB",
			walDir:    "/fake/wal",
			diskFree:  10 * giB, // 10% = 1 GiB
			wantBytes: DefaultStuckFenceEscalateMinBytes,
		},
		{
			name:      "within_range_uses_10pct",
			walDir:    "/fake/wal",
			diskFree:  80 * giB, // 10% = 8 GiB
			wantBytes: int64(8 * giB),
		},
		{
			name:      "above_max_clamps_to_16GiB",
			walDir:    "/fake/wal",
			diskFree:  500 * giB, // 10% = 50 GiB
			wantBytes: DefaultStuckFenceEscalateMaxBytes,
		},
		{
			name:      "max_uint64_clamps_to_16GiB",
			walDir:    "/fake/wal",
			diskFree:  math.MaxUint64,
			wantBytes: DefaultStuckFenceEscalateMaxBytes,
		},
		{
			name:      "explicit_positive_override_below_min",
			override:  512 << 20,
			walDir:    "/fake/wal",
			diskFree:  80 * giB,
			wantBytes: 512 << 20,
		},
		{
			name:      "explicit_positive_override_above_max",
			override:  32 << 30,
			walDir:    "/fake/wal",
			diskFree:  500 * giB,
			wantBytes: 32 << 30,
		},
		{
			name:      "explicit_negative_override_disables",
			override:  -1,
			walDir:    "/fake/wal",
			diskFree:  80 * giB,
			wantBytes: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := &Node{
				cfg: NodeConfig{
					WALDir:                  tc.walDir,
					StuckFenceEscalateBytes: tc.override,
				},
				diskSpaceProbe: func(string) (uint64, uint64) {
					return tc.diskFree, tc.diskFree * 2
				},
			}
			require.Equal(t, tc.wantBytes, n.stuckFenceByteCap())
		})
	}
}

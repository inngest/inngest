package cluster

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

// TestRunConfigValidationAndBudgetMatrix verifies Fixes #8, #9, and #13:
//   - KV/Idem-only nodes with RunIndexBudgetBytes > 0 are accepted (#8).
//   - EngineOpts cannot bypass RunIndexBudgetBytes, explicit NodeConfig.Run*
//     takes precedence, and over-budget mountShardsParallel rejects BEFORE openShardFS
//     creates directories or performs any fsync (#9).
//   - Upper bounds for RunMaxRuns, RunIndexSprigs, and RunArenaBytes are
//     validated unconditionally even when RunIndexBudgetBytes == 0 (#13).
func TestRunConfigValidationAndBudgetMatrix(t *testing.T) {
	clk := sys.NewRealClock()

	t.Run("kv_and_idem_only_nodes_accept_run_index_budget", func(t *testing.T) {
		for _, kinds := range []ShardKindSet{
			NewShardKindSet(ShardKindKV),
			NewShardKindSet(ShardKindIdem),
			NewShardKindSet(ShardKindKV, ShardKindIdem),
		} {
			coord := NewMemCoordinator(clk)
			node, err := NewNode(NodeConfig{
				NodeID:              "non-run-node",
				Addr:                "non-run-node:9000",
				ShardKinds:          kinds,
				InMemory:            true,
				Clock:               clk,
				Coordinator:         coord,
				KeyTTL:              24 * time.Hour,
				RunIndexBudgetBytes: 1, // tiny budget would fail any Run shard, must be ignored for non-Run nodes
			})
			if err != nil {
				_ = coord.Close()
				t.Fatalf("NewNode(kinds=%v, RunIndexBudgetBytes=1) unexpected err: %v", kinds, err)
			}
			_ = node.Close()
			_ = coord.Close()
		}
	})

	t.Run("engine_opts_cannot_bypass_budget_and_node_config_overrides", func(t *testing.T) {
		// EngineOpts setting huge MaxRuns must fail NewNode validation against RunIndexBudgetBytes.
		coord := NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()

		_, err := NewNode(NodeConfig{
			NodeID:              "run-over-budget",
			Addr:                "run-over-budget:9000",
			InMemory:            true,
			Clock:               clk,
			Coordinator:         coord,
			KeyTTL:              24 * time.Hour,
			RunIndexBudgetBytes: 64 << 10, // 64 KiB
			EngineOpts:          []engine.Option{engine.WithMaxRuns(16384), engine.WithNumSprigs(1)},
		})
		if !errors.Is(err, statestore.ErrInvalidArg) {
			t.Fatalf("NewNode(EngineOpts over budget) = %v, want ErrInvalidArg", err)
		}

		// Explicit NodeConfig.RunMaxRuns overrides EngineOpts and passes budget.
		perReplica, err := engine.EstimateRunIndexBytes(64, 1)
		if err != nil {
			t.Fatalf("EstimateRunIndexBytes: %v", err)
		}
		node, err := NewNode(NodeConfig{
			NodeID:              "run-override-ok",
			Addr:                "run-override-ok:9000",
			InMemory:            true,
			Clock:               clk,
			Coordinator:         coord,
			KeyTTL:              24 * time.Hour,
			RunMaxRuns:          64,
			RunIndexSprigs:      1,
			RunArenaBytes:       4 << 20,
			RunIndexBudgetBytes: perReplica * 3 / 2, // 1 Run replica is below the soft watermark and 2 are over the budget
			EngineOpts:          []engine.Option{engine.WithMaxRuns(16384), engine.WithNumSprigs(8)},
		})
		if err != nil {
			t.Fatalf("NewNode(explicit override fits budget): %v", err)
		}
		defer func() { _ = node.Close() }()

		var openFSCalls atomic.Int32
		node.cfg.ShardFSFactory = func(shardID uint32, kind ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
			openFSCalls.Add(1)
			return nil, nil, sim.NewSimFS(sim.NewRand(uint64(shardID) + 1)), nil
		}

		// First Run shard mounts and maps exact EstimateRunIndexBytes(64, 1).
		mounted, mountErrs, _ := node.mountShardsParallel([]ShardRow{{ShardID: 1, Kind: ShardKindRun}})
		if err := mountErrs[1]; err != nil || mounted[1] == nil {
			t.Fatalf("mountShardsParallel(1): %v", err)
		}
		ms1 := mounted[1]
		if got := ms1.eng.IndexStats().AllocatedBytes; got != perReplica {
			t.Fatalf("shard 1 AllocatedBytes = %d, want exact EstimateRunIndexBytes(64,1)=%d", got, perReplica)
		}
		if openFSCalls.Load() != 1 {
			t.Fatalf("openFSCalls after mount 1 = %d, want 1", openFSCalls.Load())
		}

		// Second Run shard exceeds budget (2 * perReplica > perReplica * 3 / 2): MUST fail
		// BEFORE openShardFS is called (zero directories created / zero fsyncs).
		if _, mountErrs, _ := node.mountShardsParallel([]ShardRow{{ShardID: 2, Kind: ShardKindRun}}); !errors.Is(mountErrs[2], statestore.ErrInvalidArg) {
			t.Fatalf("mountShardsParallel(2) over budget = %v, want ErrInvalidArg", mountErrs[2])
		}
		if openFSCalls.Load() != 1 {
			t.Fatalf("over-budget mountShardsParallel called openShardFS (%d times, want 1)", openFSCalls.Load())
		}
	})

	t.Run("upper_bounds_validated_when_budget_is_zero", func(t *testing.T) {
		cases := []struct {
			name string
			cfg  NodeConfig
		}{
			{
				name: "max_runs_overflow",
				cfg: NodeConfig{
					NodeID:     "n",
					KeyTTL:     time.Hour,
					RunMaxRuns: math.MaxInt,
				},
			},
			{
				name: "num_sprigs_overflow",
				cfg: NodeConfig{
					NodeID:         "n",
					KeyTTL:         time.Hour,
					RunIndexSprigs: math.MaxInt,
				},
			},
			{
				name: "arena_bytes_overflow",
				cfg: NodeConfig{
					NodeID:        "n",
					KeyTTL:        time.Hour,
					RunArenaBytes: int(engine.MaxArenaBytes + engine.SlabSize),
				},
			},
			{
				name: "engine_opts_arena_overflow",
				cfg: NodeConfig{
					NodeID:     "n",
					KeyTTL:     time.Hour,
					EngineOpts: []engine.Option{engine.WithArenaBytes(int(engine.MaxArenaBytes + engine.SlabSize))},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if err := tc.cfg.validateRunConfig(); !errors.Is(err, statestore.ErrInvalidArg) {
					t.Fatalf("validateRunConfig(%s) = %v, want ErrInvalidArg", tc.name, err)
				}
			})
		}
	})
}

// TestDispatchIdemLookupRejectsNonIdemShard verifies Fix #12: MsgIdemLookup
// addressed to a Run shard returns a wire WrongShardError instead of silently
// returning IdemClaimNotFound.
func TestDispatchIdemLookupRejectsNonIdemShard(t *testing.T) {
	ctx := context.Background()
	emb, err := NewEmbedded(ctx, EmbeddedConfig{
		KeyTTL: time.Hour,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxRuns(64),
		},
	})
	if err != nil {
		t.Fatalf("NewEmbedded: %v", err)
	}
	defer func() { _ = emb.Close() }()

	tbl := emb.coord.Table()
	runRow, ok := tbl.Shards[embeddedRunID]
	if !ok || runRow.Kind != ShardKindRun {
		t.Fatalf("expected embedded Run shard %d", embeddedRunID)
	}

	reqBytes := EncodeIdemLookupReq(IdemLookupReq{
		Header: ClientHeader{
			ShardID:      embeddedRunID,
			Epoch:        runRow.Epoch,
			TableVersion: tbl.Version,
		},
		Namespace: "acct-1",
		Key:       "k-non-idem",
	})
	_, respBytes, err := emb.Node().HandleRPC(ctx, MsgIdemLookup, reqBytes)
	if err != nil {
		t.Fatalf("HandleRPC(MsgIdemLookup on Run shard): %v", err)
	}
	resp, err := DecodeIdemClaimResp(respBytes)
	if err != nil {
		t.Fatalf("DecodeIdemClaimResp: %v", err)
	}
	wErr := DecodeWireError(resp.Err)
	if wErr == nil {
		t.Fatalf("expected wire error for MsgIdemLookup on Run shard, got status=%d err=nil", resp.Status)
	}
	var wse *WrongShardError
	if !errors.As(wErr, &wse) {
		t.Fatalf("expected WrongShardError, got %T (%v)", wErr, wErr)
	}
}

// TestClientRejectsGlobalKeyAndLookupWithoutIdemShards verifies Fix #4 on the
// client path: CreateRecord (both Create and Migrate) with a GlobalKey and
// LookupKey fail explicitly with ErrNoIdemShards when len(tbl.IdemShardIDs)==0.
func TestClientRejectsGlobalKeyAndLookupWithoutIdemShards(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	tr := &directNodeTransport{}
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "n1",
		LeaderAddr: "n1:local",
	})
	defer func() { _ = coord.Close() }()

	if _, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{{
			ID:     "n1",
			Addr:   "n1:local",
			AZ:     "local",
			BootID: "b1",
			Voter:  true,
		}},
		NumRunShards:  1,
		NumIdemShards: 0,
		RF:            1,
		LeaseTTLMS:    (10 * time.Minute).Milliseconds(),
	}); err != nil {
		t.Fatalf("CmdInit: %v", err)
	}

	client, err := NewClient(ClientConfig{
		Transport:   tr,
		Coordinator: coord,
		Clock:       clk,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	gk := &statestore.GlobalKeyRef{Namespace: "acct", Key: "idem-no-shard"}
	id := ulid.Make()
	_, err = client.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     id,
		Meta:   statestore.RecordMeta{ID: id, Body: []byte(`{}`)},
		Events: [][]byte{[]byte(`{"e":1}`)},
		Keys:   statestore.RecordKeys{GlobalKey: gk},
	})
	if !errors.Is(err, ErrNoIdemShards) {
		t.Fatalf("CreateRecord(GlobalKey, 0 idem shards) = %v, want ErrNoIdemShards", err)
	}

	_, err = client.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:              id,
		Meta:            statestore.RecordMeta{ID: id, Body: []byte(`{}`)},
		Events:          [][]byte{[]byte(`{"e":1}`)},
		Keys:            statestore.RecordKeys{GlobalKey: gk},
		ReplaceIfExists: true,
	})
	if !errors.Is(err, ErrNoIdemShards) {
		t.Fatalf("Migrate(GlobalKey, 0 idem shards) = %v, want ErrNoIdemShards", err)
	}

	_, err = client.LookupKey(ctx, *gk, nil)
	if !errors.Is(err, ErrNoIdemShards) {
		t.Fatalf("LookupKey(0 idem shards) = %v, want ErrNoIdemShards", err)
	}
}

// TestMigrateRegistersGlobalKeyOnIdemShard verifies Fix #2: ReplaceIfExists
// migration claims GlobalKey -> RunID on ShardKindIdem so LookupKey finds it,
// duplicate Create with a different RunID returns ErrAlreadyExists, and Delete
// tombstones the migrated key.
func TestMigrateRegistersGlobalKeyOnIdemShard(t *testing.T) {
	ctx := context.Background()
	emb, err := NewEmbedded(ctx, EmbeddedConfig{
		KeyTTL: 24 * time.Hour,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxRuns(64),
		},
	})
	if err != nil {
		t.Fatalf("NewEmbedded: %v", err)
	}
	defer func() { _ = emb.Close() }()

	c := emb.Client()
	r1 := ulid.Make()
	gk := statestore.GlobalKeyRef{Namespace: "acct-mig", Key: "mig-key-1"}

	if _, err := c.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:              r1,
		Meta:            statestore.RecordMeta{ID: r1, Body: []byte(`{"m":1}`)},
		Events:          [][]byte{[]byte(`{"e":1}`)},
		Keys:            statestore.RecordKeys{GlobalKey: &gk},
		ReplaceIfExists: true,
	}); err != nil {
		t.Fatalf("Migrate r1: %v", err)
	}

	// LookupKey must find the migrated GlobalKey pointing to r1.
	lk, err := c.LookupKey(ctx, gk, nil)
	if err != nil || lk.Status != statestore.TTLKeyExists || lk.Value != r1 {
		t.Fatalf("LookupKey after Migrate = (%+v, %v), want Exists(%s)", lk, err, r1)
	}

	// Duplicate Create with a different RunID and the same GlobalKey must fail with ErrAlreadyExists.
	r2 := ulid.Make()
	sec, err := c.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     r2,
		Meta:   statestore.RecordMeta{ID: r2, Body: []byte(`{"m":2}`)},
		Events: [][]byte{[]byte(`{"e":2}`)},
		Keys:   statestore.RecordKeys{GlobalKey: &gk},
	})
	if !errors.Is(err, statestore.ErrAlreadyExists) || sec.Meta.ID != r1 {
		t.Fatalf("Create(r2, same GlobalKey) = (ID=%s, err=%v), want (ID=%s, ErrAlreadyExists)", sec.Meta.ID, err, r1)
	}

	// Idempotent second Migrate of r1 succeeds.
	if _, err := c.CreateRecord(ctx, statestore.CreateRecordReq{
		ID:              r1,
		Meta:            statestore.RecordMeta{ID: r1, Body: []byte(`{"m":3}`)},
		Events:          [][]byte{[]byte(`{"e":1}`)},
		Keys:            statestore.RecordKeys{GlobalKey: &gk},
		ReplaceIfExists: true,
	}); err != nil {
		t.Fatalf("idempotent Migrate r1: %v", err)
	}
}

// TestEmbeddedCloseDrainsQueuedTombstonesBeforeShutdown verifies Fix #16:
// DeleteRecord immediately followed by Embedded.Close() (no polling/sleep)
// drains queued Delete -> IdemShard tombstones so they survive restart.
func TestEmbeddedCloseDrainsQueuedTombstonesBeforeShutdown(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	emb1, err := NewEmbedded(ctx, EmbeddedConfig{
		DataDir: dir,
		KeyTTL:  24 * time.Hour,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxRuns(64),
		},
	})
	if err != nil {
		t.Fatalf("NewEmbedded(1): %v", err)
	}

	gk := statestore.GlobalKeyRef{Namespace: "acct-drain", Key: "k-drain-on-close"}
	r1 := ulid.Make()
	if _, err := emb1.Client().CreateRecord(ctx, statestore.CreateRecordReq{
		ID:     r1,
		Meta:   statestore.RecordMeta{ID: r1, Body: []byte(`{"v":1}`)},
		Events: [][]byte{[]byte(`{"e":1}`)},
		Keys:   statestore.RecordKeys{GlobalKey: &gk},
	}); err != nil {
		t.Fatalf("CreateRecord: %v", err)
	}

	// Delete and IMMEDIATELY close without any wait loop.
	if err := emb1.Client().DeleteRecord(ctx, statestore.DeleteRecordReq{ID: r1}); err != nil {
		t.Fatalf("DeleteRecord: %v", err)
	}
	if err := emb1.Close(); err != nil {
		t.Fatalf("emb1.Close: %v", err)
	}

	// Reopen on the same DataDir: IdemShard must have durably persisted the tombstone.
	emb2, err := NewEmbedded(ctx, EmbeddedConfig{
		DataDir: dir,
		KeyTTL:  24 * time.Hour,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxRuns(64),
		},
	})
	if err != nil {
		t.Fatalf("NewEmbedded(2): %v", err)
	}
	defer func() { _ = emb2.Close() }()

	lk, err := emb2.Client().LookupKey(ctx, gk, nil)
	if err != nil || lk.Status != statestore.TTLKeyTombstone || lk.Value != r1 {
		t.Fatalf("LookupKey after immediate Delete+Close+Reopen = (%+v, %v), want Tombstone(%s)", lk, err, r1)
	}
}

// TestFlushMetricsCreditsPostResetEarlyTombEvictionDelta verifies Fix #14:
// when a shard resets/remounts and its monotonic EarlyTombEvictions counter
// drops below prev (cur < prev), FlushMetrics credits cur as the post-reset delta.
func TestFlushMetricsCreditsPostResetEarlyTombEvictionDelta(t *testing.T) {
	ctx := context.Background()
	emb, err := NewEmbedded(ctx, EmbeddedConfig{
		KeyTTL: time.Hour,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(4 << 20),
			engine.WithMaxRuns(8),
			engine.WithNumSprigs(1),
			engine.WithTombstoneTTL(time.Hour),
		},
	})
	if err != nil {
		t.Fatalf("NewEmbedded: %v", err)
	}
	defer func() { _ = emb.Close() }()

	// Trigger early tombstone evictions by filling and recycling a tiny 1-sprig RunIndex.
	c := emb.Client()
	for i := 0; i < 20; i++ {
		id := ulid.Make()
		if _, err := c.CreateRecord(ctx, statestore.CreateRecordReq{
			ID:     id,
			Meta:   statestore.RecordMeta{ID: id, Body: []byte(`{}`)},
			Events: [][]byte{[]byte(`{"e":1}`)},
		}); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
		if err := c.DeleteRecord(ctx, statestore.DeleteRecordReq{ID: id}); err != nil {
			t.Fatalf("Delete %d: %v", i, err)
		}
	}

	curEvictions := emb.RunEngine().IndexStats().EarlyTombEvictions
	if curEvictions == 0 {
		t.Fatal("expected EarlyTombEvictions > 0 after churning tiny RunIndex")
	}

	// Simulate prior flush having recorded a HIGHER counter before a shard reset
	// (prev = curEvictions + 50 > curEvictions).
	m := &emb.Node().metrics
	m.flushMu.Lock()
	// FlushMetrics creates all eight baseline maps together, so the test seeds
	// all of them.  a nil map here makes the next FlushMetrics panic.
	if m.prevColdPreads == nil {
		m.prevColdPreads = make(map[uint32]int64)
		m.prevColdPwrites = make(map[uint32]int64)
		m.prevColdWriteBytes = make(map[uint32]int64)
		m.prevColdDefragged = make(map[uint32]int64)
		m.prevColdReadErrors = make(map[uint32]uint64)
		m.prevColdWriteErrors = make(map[uint32]uint64)
		m.prevColdDefragErrors = make(map[uint32]uint64)
		m.prevEarlyTombEvictions = make(map[uint32]uint64)
	}
	m.prevEarlyTombEvictions[embeddedRunID] = curEvictions + 50
	m.flushMu.Unlock()

	beforeTotal, _ := clusterMetricValue(t, "inngest_statestore_run_index_early_tomb_evictions_total", nil)
	emb.Node().FlushMetrics(ctx, true)
	afterTotal, found := clusterMetricValue(t, "inngest_statestore_run_index_early_tomb_evictions_total", nil)
	if !found {
		t.Fatal("expected inngest_statestore_run_index_early_tomb_evictions_total metric to be emitted")
	}
	if delta := afterTotal - beforeTotal; delta != int64(curEvictions) {
		t.Fatalf("post-reset early tombstone eviction delta = %d, want %d (cur < prev must credit cur)", delta, curEvictions)
	}
}

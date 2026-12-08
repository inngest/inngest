package cluster_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	execstatestore "github.com/inngest/inngest/pkg/experimental/statestore/adapters/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

func TestNewNodeTTLValidationAndOverridesEngineOpts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	// 1. NewNode rejects non-positive KeyTTL with statestore.ErrInvalidArg,
	// while deprecated ClaimTTL is optional and accepted at <= 0.
	badCases := []struct {
		name     string
		keyTTL   time.Duration
		claimTTL time.Duration
	}{
		{name: "both_zero", keyTTL: 0, claimTTL: 0},
		{name: "key_ttl_zero", keyTTL: 0, claimTTL: 5 * time.Minute},
		{name: "key_ttl_negative", keyTTL: -time.Second, claimTTL: 5 * time.Minute},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			n, err := cluster.NewNode(cluster.NodeConfig{
				NodeID:   "n-bad",
				Addr:     "n-bad:9000",
				WALFS:    sim.NewSimFS(sim.NewRand(1)),
				Clock:    clk,
				KeyTTL:   tc.keyTTL,
				ClaimTTL: tc.claimTTL,
			})
			if n != nil {
				_ = n.Close()
			}
			if !errors.Is(err, statestore.ErrInvalidArg) {
				t.Fatalf("NewNode(%s) err = %v, want statestore.ErrInvalidArg", tc.name, err)
			}
		})
	}
	t.Run("claim_ttl_optional_zero", func(t *testing.T) {
		n, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:   "n-ok",
			Addr:     "n-ok:9000",
			WALFS:    sim.NewSimFS(sim.NewRand(2)),
			Clock:    clk,
			KeyTTL:   24 * time.Hour,
			ClaimTTL: 0,
		})
		if err != nil {
			t.Fatalf("NewNode(claim_ttl=0) err = %v, want nil", err)
		}
		_ = n.Close()
	})

	t.Run("run_sizing_and_budget_validation", func(t *testing.T) {
		perShard, err := engine.EstimateInitialRunIndexBytes(1024, 0, 4)
		if err != nil {
			t.Fatalf("EstimateInitialRunIndexBytes: %v", err)
		}
		// minFit is the smallest budget that keeps the initial footprint of 2
		// shards below the soft watermark.
		minFit := perShard*2*1000/engine.DefaultRunIndexSoftWatermarkPermille + 1
		if err := cluster.ValidateRunIndexBudget(minFit, 1024, 4, 2); err != nil {
			t.Fatalf("ValidateRunIndexBudget below the soft watermark failed: %v", err)
		}
		if err := cluster.ValidateRunIndexBudget(minFit-1, 1024, 4, 2); !errors.Is(err, statestore.ErrInvalidArg) {
			t.Fatalf("ValidateRunIndexBudget at the soft watermark err = %v, want ErrInvalidArg", err)
		}
		if err := cluster.ValidateRunIndexBudget(perShard*2-1, 1024, 4, 2); !errors.Is(err, statestore.ErrInvalidArg) {
			t.Fatalf("ValidateRunIndexBudget under-budget err = %v, want ErrInvalidArg", err)
		}
		// Reject invalid Run config in NewNode.
		n, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:           "n-bad-hwm",
			Addr:             "n-bad-hwm:9000",
			WALFS:            sim.NewSimFS(sim.NewRand(3)),
			Clock:            clk,
			KeyTTL:           time.Hour,
			RunHighWaterMark: 1.5,
		})
		if n != nil {
			_ = n.Close()
		}
		if !errors.Is(err, statestore.ErrInvalidArg) {
			t.Fatalf("NewNode(RunHighWaterMark=1.5) err = %v, want ErrInvalidArg", err)
		}

		// Verify Run sizing options forward into mounted Run shards.
		coord2 := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord2.Close() }()
		if _, err := coord2.Propose(ctx, cluster.Command{
			Type:         cluster.CmdInit,
			Nodes:        []cluster.NodeRow{{ID: "n-sized", Addr: "n-sized:9000", AZ: "az-a", BootID: "b1", Voter: true}},
			RF:           1,
			NumRunShards: 1,
		}); err != nil {
			t.Fatalf("CmdInit: %v", err)
		}
		mt2 := cluster.NewMemTransport(clk)
		n2, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:              "n-sized",
			Addr:                "n-sized:9000",
			BootID:              "b1",
			RF:                  1,
			DataDir:             t.TempDir(),
			Clock:               clk,
			Coordinator:         coord2,
			Transport:           mt2.Client("n-sized:9000"),
			KeyTTL:              time.Hour,
			RunMaxRuns:          1024,
			RunIndexSprigs:      4,
			RunArenaBytes:       2 * engine.SlabSize,
			RunFlushAge:         30 * time.Second,
			RunHighWaterMark:    0.7,
			RunMaintInterval:    -1, // disable background ticks on SimClock
			RunIndexBudgetBytes: perShard * 2,
		})
		if err != nil {
			t.Fatalf("NewNode(n-sized): %v", err)
		}
		defer func() { _ = n2.Close() }()
		shards := n2.AllShardsDebug()
		if len(shards) != 1 {
			t.Fatalf("expected 1 mounted run shard, got %d", len(shards))
		}
		if shards[0].RunIndexBytes != perShard || shards[0].HotSlabCapacity != 2*engine.SlabSize {
			t.Fatalf("mounted Run shard sizing mismatch: bytes=%d (want %d), slabCap=%d (want %d)",
				shards[0].RunIndexBytes, perShard, shards[0].HotSlabCapacity, 2*engine.SlabSize)
		}
	})

	// 2. NodeConfig.KeyTTL and NodeConfig.ClaimTTL override any WithKeyTTL/WithClaimTTL
	// passed inside EngineOpts so run shards and idem shards never diverge.
	mt := cluster.NewMemTransport(clk)
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	if _, err := coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdInit,
		Nodes:         []cluster.NodeRow{{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "n1-boot-1", Voter: true}},
		RF:            1,
		NumRunShards:  1,
		NumIdemShards: 1,
	}); err != nil {
		t.Fatalf("CmdInit: %v", err)
	}

	const (
		nodeKeyTTL   = 10 * time.Minute
		nodeClaimTTL = 2 * time.Minute
	)
	n1, err := cluster.NewNode(cluster.NodeConfig{
		NodeID: "n1",
		Addr:   "n1:9000",
		AZ:     "az-a",
		BootID: "n1-boot-1",
		WALFS:  sim.NewSimFS(sim.NewRand(10)),
		ShardFSFactory: func(shardID uint32, _ cluster.ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
			r := sim.NewRand(uint64(100 + shardID))
			return sim.NewSimFS(r.Derive("cold")), sim.NewSimFS(r.Derive("aux")), sim.NewSimFS(r.Derive("catchup")), nil
		},
		Clock:          clk,
		Coordinator:    coord,
		Transport:      mt.Client("n1:9000"),
		ReportInterval: 50 * time.Millisecond,
		KeyTTL:         nodeKeyTTL,
		ClaimTTL:       nodeClaimTTL,
		// Pass much longer TTLs in EngineOpts; NodeConfig values must win.
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(16 << 20),
			engine.WithMaxRuns(256),
			engine.WithKeyTTL(48 * time.Hour),
		},
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = n1.Close() }()
	mt.Register("n1:9000", n1.HandleRPC)
	if err := n1.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	waitUntil(t, 5*time.Second, "single-node run and idem shards open", func() bool {
		tbl := coord.Table()
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := n1.Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				return false
			}
		}
		return true
	})

	runShardID := coord.Table().RunShardIDs[0]
	idemShardID := coord.Table().IdemShardIDs[0]
	eng := n1.Engine(runShardID)
	idemStore := n1.IdemStore(idemShardID)
	if eng == nil || idemStore == nil {
		t.Fatalf("expected mounted engine and idemStore")
	}

	acct := uuid.New()
	env := uuid.New()
	app := uuid.New()
	fn := uuid.New()
	run1 := statev2.ID{
		RunID:      ulid.MustNew(uint64(clk.NowMS()), nil),
		FunctionID: fn,
		Tenant:     statev2.Tenant{AccountID: acct, EnvID: env, AppID: app},
	}

	// Create a run on the run shard and claim a key on the idem shard:
	// the idem shard key must expire after nodeKeyTTL (10m), NOT after EngineOpts' 48h.
	if _, err := extCreate(ctx, eng, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     run1,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: "override-key"}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"e"}`)},
	}); err != nil {
		t.Fatalf("Create run1: %v", err)
	}
	if _, st, err := idemStore.Claim(ctx, acct.String(), "override-key", run1.RunID, 0); err != nil || st != cluster.IdemClaimCreated {
		t.Fatalf("idemStore.Claim = (%v, %v), want Created", st, err)
	}

	// Advance 3m (< nodeKeyTTL 10m): idem key stays live.
	// Refresh node heartbeat report after the simulated clock jump so the shard lease stays valid.
	clk.Advance(3 * time.Minute)
	if _, err := n1.SendReport(ctx); err != nil {
		t.Fatalf("SendReport after 3m: %v", err)
	}
	if _, st := idemStore.Lookup(acct.String(), "override-key"); st != cluster.IdemClaimExists {
		t.Fatalf("idemStore key at 3m = %v, want Exists", st)
	}

	// Advance past nodeKeyTTL (10m): idem-shard key expires.
	clk.Advance(8 * time.Minute)
	if _, err := n1.SendReport(ctx); err != nil {
		t.Fatalf("SendReport after 11m: %v", err)
	}
	if _, st := idemStore.Lookup(acct.String(), "override-key"); st != cluster.IdemClaimNotFound {
		t.Fatalf("idemStore key at 11m (> nodeKeyTTL 10m) = %v, want NotFound", st)
	}
}

type tombstoneOwnerCluster struct {
	clk               sys.Clock
	coord             *cluster.MemCoordinator
	nodes             map[string]*cluster.Node
	client            *cluster.Client
	tombstoneRPCsDone atomic.Int64
	cancel            context.CancelFunc
}

func newTombstoneOwnerCluster(t *testing.T, numRunShards, numIdemShards int) *tombstoneOwnerCluster {
	t.Helper()

	clk := sys.NewRealClock()
	mt := cluster.NewMemTransport(clk)
	coord := cluster.NewMemCoordinator(clk)

	nodeIDs := []string{"n1", "n2", "n3"}
	azs := []string{"az-a", "az-b", "az-c"}
	initRows := make([]cluster.NodeRow, len(nodeIDs))
	seeds := make([]string, len(nodeIDs))
	for i, id := range nodeIDs {
		addr := id + ":9000"
		seeds[i] = addr
		initRows[i] = cluster.NodeRow{
			ID:     id,
			Addr:   addr,
			AZ:     azs[i],
			BootID: id + "-boot-1",
			Voter:  true,
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	if _, err := coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdInit,
		Nodes:         initRows,
		RF:            2,
		NumRunShards:  numRunShards,
		NumIdemShards: numIdemShards,
	}); err != nil {
		cancel()
		t.Fatalf("CmdInit: %v", err)
	}

	tc := &tombstoneOwnerCluster{
		clk:    clk,
		coord:  coord,
		nodes:  make(map[string]*cluster.Node, len(nodeIDs)),
		cancel: cancel,
	}

	for i, id := range nodeIDs {
		addr := id + ":9000"
		nodeIdx := i
		node, err := cluster.NewNode(cluster.NodeConfig{
			NodeID: id,
			Addr:   addr,
			AZ:     azs[i],
			BootID: id + "-boot-1",
			WALFS:  sim.NewSimFS(sim.NewRand(uint64(700 + i))),
			ShardFSFactory: func(shardID uint32, _ cluster.ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
				r := sim.NewRand(uint64(10_000*nodeIdx + int(shardID) + 1))
				return sim.NewSimFS(r.Derive("cold")), sim.NewSimFS(r.Derive("aux")), sim.NewSimFS(r.Derive("catchup")), nil
			},
			Clock:          clk,
			Coordinator:    coord,
			Transport:      mt.Client(addr),
			ReportInterval: 50 * time.Millisecond,
			KeyTTL:         24 * time.Hour,
			ClaimTTL:       5 * time.Minute,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(16 << 20),
				engine.WithMaxRuns(512),
			},
		})
		if err != nil {
			cancel()
			t.Fatalf("NewNode %s: %v", id, err)
		}
		tc.nodes[id] = node
		n := node
		mt.Register(addr, func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			respID, respBytes, err := n.HandleRPC(rpcCtx, msgID, payload)
			if msgID == cluster.MsgIdemTombstoneReq && err == nil {
				tc.tombstoneRPCsDone.Add(1)
			}
			return respID, respBytes, err
		})
	}

	for _, id := range nodeIDs {
		if err := tc.nodes[id].Start(ctx); err != nil {
			cancel()
			t.Fatalf("Start %s: %v", id, err)
		}
	}

	waitUntil(t, 5*time.Second, "all shards open", func() bool {
		tbl := coord.Table()
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
				return false
			}
			rep := tc.nodes[sr.Primary].Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				return false
			}
		}
		return true
	})

	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:   mt.Client("client"),
		Coordinator: coord,
		Seeds:       seeds,
		Clock:       clk,
	})
	if err != nil {
		cancel()
		for _, n := range tc.nodes {
			_ = n.Close()
		}
		_ = tc.coord.Close()
		t.Fatalf("NewClient: %v", err)
	}
	tc.client = client

	t.Cleanup(func() {
		tc.cancel()
		for _, n := range tc.nodes {
			_ = n.Close()
		}
		_ = tc.coord.Close()
	})
	return tc
}

func runMigratedDeleteOwnerCheck(t *testing.T, wantSameShard bool) {
	t.Helper()
	ctx := context.Background()
	tc := newTombstoneOwnerCluster(t, 4, 2)
	tbl := tc.coord.Table()

	rng := sim.NewRand(8801)
	acct := rng.NewUUID()
	env := rng.NewUUID()
	app := rng.NewUUID()
	fn := rng.NewUUID()

	baseMS := uint64(tc.clk.NowMS())
	runB := statev2.ID{
		RunID:      rng.NewULID(baseMS),
		FunctionID: fn,
		Tenant:     statev2.Tenant{AccountID: acct, EnvID: env, AppID: app},
	}
	shardB, _, ok := tbl.RouteRun(runB.RunID)
	if !ok {
		t.Fatalf("RouteRun(runB) failed")
	}

	// Pick runA that hashes to either the same RunShard or a different RunShard from runB.
	var runA statev2.ID
	var shardA cluster.ShardRow
	for i := uint64(1); i < 10_000; i++ {
		cand := rng.NewULID(baseMS + i)
		sr, _, ok := tbl.RouteRun(cand)
		if !ok {
			continue
		}
		same := sr.ShardID == shardB.ShardID
		if same == wantSameShard {
			runA = statev2.ID{
				RunID:      cand,
				FunctionID: fn,
				Tenant:     statev2.Tenant{AccountID: acct, EnvID: env, AppID: app},
			}
			shardA = sr
			break
		}
	}
	if runA.RunID == (ulid.ULID{}) {
		t.Fatalf("failed to find runA with wantSameShard=%v", wantSameShard)
	}
	if (shardA.ShardID == shardB.ShardID) != wantSameShard {
		t.Fatalf("shardA=%d shardB=%d wantSameShard=%v", shardA.ShardID, shardB.ShardID, wantSameShard)
	}

	const idemKey = "shared-migrated-global-key"

	// 1. Create Run B with global key K -> Run B owns K on IdemShard (and on shardB).
	if _, err := extCreate(ctx, tc.client, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     runB,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: idemKey}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"runB"}`)},
	}); err != nil {
		t.Fatalf("Create(runB): %v", err)
	}

	// 2. Migrate Run A with the same key K onto shardA (cross-shard or same-shard).
	if err := extMigrate(ctx, tc.client, statev2.MigrateState{
		Metadata: statev2.Metadata{
			ID:     runA,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: idemKey}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"runA"}`)},
	}); err != nil {
		t.Fatalf("Migrate(runA): %v", err)
	}

	// 3. Delete Run A -> Run A's shard emits global tombstone carrying Run A's ID.
	beforeRPCs := tc.tombstoneRPCsDone.Load()
	if err := tc.client.DeleteRecord(ctx, record.DeleteRecordReq{ID: runA.RunID}); err != nil {
		t.Fatalf("Delete(runA): %v", err)
	}

	// Wait until the global tombstone RPC from Run A's delete has been processed
	// by the IdemShard primary.
	waitUntil(t, 5*time.Second, "global tombstone RPC delivered for runA delete", func() bool {
		return tc.tombstoneRPCsDone.Load() > beforeRPCs
	})

	// 4. Verify IdemShard still has K live and owned by Run B (not tombstoned!).
	idemRow, ok := tbl.RouteIdem(acct.String(), idemKey)
	if !ok {
		t.Fatalf("RouteIdem failed")
	}
	idemStore := tc.nodes[idemRow.Primary].IdemStore(idemRow.ShardID)
	if gotID, st := idemStore.Lookup(acct.String(), idemKey); st != cluster.IdemClaimExists || gotID != runB.RunID {
		t.Fatalf("IdemStore.Lookup after Delete(runA) = (%v, %v), want (%v, Exists)", gotID, st, runB.RunID)
	}

	// 5. Verify Client.LookupKey returns Run B as live (Status=TTLKeyExists).
	keysB := execstatestore.RecordKeysForCreate(runB, idemKey)
	res, err := tc.client.LookupKey(ctx, *keysB.GlobalKey, &record.LocalKeyFallback{
		RouteID: runB.RunID,
		Key:     keysB.LocalKeys[0],
	})
	if err != nil {
		t.Fatalf("LookupKey after Delete(runA): %v", err)
	}
	if res.Status != record.TTLKeyExists || res.Value != runB.RunID {
		t.Fatalf("LookupKey = %+v, want Status=TTLKeyExists Value=%v", res, runB.RunID)
	}

	// 6. Verify subsequent Create with K returns ErrAlreadyExists (Run B live), NOT ErrTombstoned!
	runC := statev2.ID{
		RunID:      rng.NewULID(uint64(tc.clk.NowMS())),
		FunctionID: fn,
		Tenant:     statev2.Tenant{AccountID: acct, EnvID: env, AppID: app},
	}
	if _, err := extCreate(ctx, tc.client, statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     runC,
			Config: *statev2.InitConfig(&statev2.Config{FunctionVersion: 1, Idempotency: idemKey}),
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"runC"}`)},
	}); !errors.Is(err, statestore.ErrAlreadyExists) {
		t.Fatalf("Create(runC, K) err = %v, want statestore.ErrAlreadyExists (NOT ErrTombstoned)", err)
	}

	// 7. Run B itself must still exist and be readable.
	_ = keysB
	if ex, err := tc.client.RecordExists(ctx, runB.RunID); err != nil || !ex {
		t.Fatalf("Exists(runB) = (%v, %v), want (true, nil)", ex, err)
	}
	_ = fmt.Sprintf("verified wantSameShard=%v shardA=%d shardB=%d", wantSameShard, shardA.ShardID, shardB.ShardID)
}

func TestMigratedRunDeleteCrossShardPreservesOtherOwnerGlobalKey(t *testing.T) {
	runMigratedDeleteOwnerCheck(t, false)
}

func TestMigratedRunDeleteSameShardPreservesOtherOwnerGlobalKey(t *testing.T) {
	runMigratedDeleteOwnerCheck(t, true)
}

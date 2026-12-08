package cluster_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestValidateRunIndexBudgetRejectsInitialFootprintAtSoftWatermark checks
// that the validation refuses a budget when the initial run index footprint
// of the node is at or above the soft watermark.  such a node rejects every
// create that needs a new sprig page from startup, so its run index never
// grows.
func TestValidateRunIndexBudgetRejectsInitialFootprintAtSoftWatermark(t *testing.T) {
	const (
		maxRuns     = 1024
		initialRuns = 256
		numSprigs   = 4
	)
	perReplica, err := engine.EstimateInitialRunIndexBytes(maxRuns, initialRuns, numSprigs)
	if err != nil {
		t.Fatalf("EstimateInitialRunIndexBytes: %v", err)
	}
	permille := int64(engine.DefaultRunIndexSoftWatermarkPermille)
	// with 17 replicas the footprint is exactly 85% of a whole byte budget.
	if exact := 17 * perReplica * 1000; exact%permille != 0 {
		t.Fatalf("footprint %d bytes of 17 replicas is not exactly at the watermark of any budget", 17*perReplica)
	}
	for _, replicas := range []int{1, 3, 17} {
		required := int64(replicas) * perReplica
		// lastRejected is the largest budget that puts the footprint at the
		// watermark.  one more byte puts the footprint below it.
		lastRejected := required * 1000 / permille
		cases := []struct {
			name   string
			budget int64
			ok     bool
		}{
			{
				name:   "84.9%",
				budget: required * 1000 / 849,
				ok:     true,
			},
			{
				name:   "one byte below the watermark",
				budget: lastRejected + 1,
				ok:     true,
			},
			{
				name:   "at the watermark",
				budget: lastRejected,
				ok:     false,
			},
			{
				name:   "85%",
				budget: required * 100 / 85,
				ok:     false,
			},
			{
				name:   "90%",
				budget: required * 100 / 90,
				ok:     false,
			},
			{
				name:   "100%",
				budget: required,
				ok:     false,
			},
			{
				name:   "above 100%",
				budget: required - 1,
				ok:     false,
			},
		}
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%d replicas %s", replicas, tc.name), func(t *testing.T) {
				err := cluster.ValidateRunIndexBudgetWithInitial(tc.budget, maxRuns, initialRuns, numSprigs, replicas)
				if tc.ok {
					if err != nil {
						t.Fatalf("budget %d bytes with footprint %d bytes: %v", tc.budget, required, err)
					}
					return
				}
				if !errors.Is(err, statestore.ErrInvalidArg) {
					t.Fatalf("budget %d bytes with footprint %d bytes: err = %v, want ErrInvalidArg", tc.budget, required, err)
				}
				if tc.budget < required {
					return
				}
				msg := err.Error()
				for _, want := range []string{
					fmt.Sprintf("%d bytes", required),
					fmt.Sprintf("budget %d bytes", tc.budget),
					fmt.Sprintf("%.1f%% soft watermark", float64(permille)/10),
				} {
					if !strings.Contains(msg, want) {
						t.Fatalf("error %q does not name %q", msg, want)
					}
				}
			})
		}
	}
}

// TestValidateRunIndexBudgetMatchesEngineSoftPressure checks that a budget
// the validation accepts gives an engine below the soft watermark at boot,
// and a budget it rejects gives an engine at the soft watermark at boot.
func TestValidateRunIndexBudgetMatchesEngineSoftPressure(t *testing.T) {
	const (
		maxRuns     = 1024
		initialRuns = 256
		numSprigs   = 4
	)
	perReplica, err := engine.EstimateInitialRunIndexBytes(maxRuns, initialRuns, numSprigs)
	if err != nil {
		t.Fatalf("EstimateInitialRunIndexBytes: %v", err)
	}
	lastRejected := perReplica * 1000 / int64(engine.DefaultRunIndexSoftWatermarkPermille)
	for _, budgetBytes := range []int64{lastRejected, lastRejected + 1} {
		verr := cluster.ValidateRunIndexBudgetWithInitial(budgetBytes, maxRuns, initialRuns, numSprigs, 1)
		budget := engine.NewRunIndexBudget(budgetBytes)
		eng, err := engine.New(
			engine.WithClock(sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))),
			engine.WithArenaBytes(8<<20),
			engine.WithMaxRuns(maxRuns),
			engine.WithInitialMaxRuns(initialRuns),
			engine.WithNumSprigs(numSprigs),
			engine.WithRunIndexBudget(budget),
			engine.WithKeyTTL(time.Hour),
		)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		used, soft := budget.UsedBytes(), budget.SoftPressure()
		_ = eng.Close()
		if used != perReplica {
			t.Fatalf("engine reserved %d bytes at boot, estimate is %d bytes", used, perReplica)
		}
		if (verr != nil) != soft {
			t.Fatalf("budget %d bytes with footprint %d bytes: validation err = %v, engine soft pressure at boot = %v",
				budgetBytes, perReplica, verr, soft)
		}
	}
}

// TestRunShardMountAllowsSoftWatermarkUpToBudget checks that a Run shard
// mount during a table apply is limited by the full budget only.  the third
// mount moves the node from 60% to 90% of the budget and succeeds.  the
// fourth mount goes to 120% and fails, and that shard stays unmounted.
func TestRunShardMountAllowsSoftWatermarkUpToBudget(t *testing.T) {
	const (
		maxRuns       = 256
		numSprigs     = 1
		numRunShards  = 4
		mountedShards = 3
	)
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	perShard, err := engine.EstimateInitialRunIndexBytes(maxRuns, 0, numSprigs)
	if err != nil {
		t.Fatalf("EstimateInitialRunIndexBytes: %v", err)
	}
	budgetBytes := perShard * mountedShards * 100 / 90
	permille := int64(engine.DefaultRunIndexSoftWatermarkPermille)
	if perShard*(mountedShards-1)*1000 >= budgetBytes*permille || perShard*mountedShards*1000 < budgetBytes*permille {
		t.Fatalf("budget %d bytes does not put %d shards of %d bytes across the soft watermark", budgetBytes, mountedShards, perShard)
	}

	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)
	node, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:              "n1",
		Addr:                "n1:9000",
		AZ:                  "az-a",
		BootID:              "n1-boot-1",
		Voter:               true,
		RF:                  1,
		InMemory:            true,
		Clock:               clk,
		Coordinator:         coord,
		Transport:           mt.Client("n1:9000"),
		KeyTTL:              time.Hour,
		RunMaxRuns:          maxRuns,
		RunIndexSprigs:      numSprigs,
		RunArenaBytes:       4 << 20,
		RunMaintInterval:    -1,
		RunIndexBudgetBytes: budgetBytes,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = node.Close() }()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{{
			ID:     "n1",
			Addr:   "n1:9000",
			AZ:     "az-a",
			BootID: "n1-boot-1",
			Voter:  true,
		}},
		RF:            1,
		NumRunShards:  numRunShards,
		NumIdemShards: 1,
		LeaseTTLMS:    (10 * time.Second).Milliseconds(),
	})
	if err != nil {
		t.Fatalf("CmdInit: %v", err)
	}
	if err := node.ReconcileTable(ctx, tbl); !errors.Is(err, statestore.ErrInvalidArg) {
		t.Fatalf("ReconcileTable with a shard over the budget = %v, want ErrInvalidArg", err)
	}
	for i, sid := range tbl.RunShardIDs {
		mounted := node.Engine(sid) != nil
		if mounted != (i < mountedShards) {
			t.Fatalf("run shard %d (index %d) mounted = %v, want %v with budget %d bytes and %d bytes per shard",
				sid, i, mounted, i < mountedShards, budgetBytes, perShard)
		}
	}
	budget := node.RunIndexBudget()
	if got := budget.UsedBytes(); got != perShard*mountedShards {
		t.Fatalf("budget use %d bytes, want %d", got, perShard*mountedShards)
	}
	if !budget.SoftPressure() {
		t.Fatalf("budget use %d of %d bytes is below the soft watermark", budget.UsedBytes(), budgetBytes)
	}
}

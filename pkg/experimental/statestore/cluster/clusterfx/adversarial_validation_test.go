package clusterfx

import (
	"math"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/stretchr/testify/require"
)

// TestConfigValidateAdversarialMatrix verifies Fixes #4, #8, #9, and #13 on
// clusterfx.Config.Validate():
//   - Run shards enabled without IdemShardCount > 0 is rejected (#4).
//   - KV-only / Idem-only nodes with RunIndexBudgetBytes > 0 are accepted (#8).
//   - EngineOpts cannot bypass RunIndexBudgetBytes (#9).
//   - Upper bounds for RunMaxRuns, RunIndexSprigs, and RunArenaBytes are
//     enforced unconditionally even when RunIndexBudgetBytes == 0 (#13).
func TestConfigValidateAdversarialMatrix(t *testing.T) {
	base := func() Config {
		return Config{
			NodeID:            "node-1",
			BindAddr:          "127.0.0.1:9001",
			RaftAddr:          "127.0.0.1:9002",
			DataDir:           t.TempDir(),
			ShardCount:        4,
			IdemShardCount:    1,
			ReplicationFactor: 1,
			KeyTTL:            24 * time.Hour,
		}
	}

	t.Run("run_shards_without_idem_shards_rejected", func(t *testing.T) {
		cfg := base()
		cfg.ShardCount = 4
		cfg.IdemShardCount = 0
		err := cfg.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "IdemShardCount")
	})

	t.Run("kv_only_node_with_run_index_budget_accepted", func(t *testing.T) {
		cfg := base()
		cfg.ShardKinds = cluster.NewShardKindSet(cluster.ShardKindKV)
		cfg.ShardCount = 0
		cfg.IdemShardCount = 0
		cfg.KVShardCount = 2
		cfg.Tuning.KVUseMemEngine = true
		cfg.Tuning.RunIndexBudgetBytes = 1 // tiny budget must be ignored for KV-only nodes
		require.NoError(t, cfg.Validate())
	})

	t.Run("engine_opts_cannot_bypass_run_index_budget", func(t *testing.T) {
		cfg := base()
		cfg.Tuning.RunIndexBudgetBytes = 64 << 10
		cfg.Tuning.EngineOpts = []engine.Option{engine.WithMaxRuns(16384), engine.WithNumSprigs(1)}
		err := cfg.Validate()
		require.ErrorIs(t, err, statestore.ErrInvalidArg)
		require.ErrorContains(t, err, "run index budget")
	})

	t.Run("upper_bounds_enforced_when_budget_is_zero", func(t *testing.T) {
		cfg := base()
		cfg.Tuning.RunMaxRuns = math.MaxInt
		require.ErrorIs(t, cfg.Validate(), statestore.ErrInvalidArg)

		cfg = base()
		cfg.Tuning.RunIndexSprigs = math.MaxInt
		require.ErrorIs(t, cfg.Validate(), statestore.ErrInvalidArg)

		cfg = base()
		cfg.Tuning.RunArenaBytes = int(engine.MaxArenaBytes + engine.SlabSize)
		require.ErrorIs(t, cfg.Validate(), statestore.ErrInvalidArg)

		cfg = base()
		cfg.Tuning.EngineOpts = []engine.Option{engine.WithArenaBytes(int(engine.MaxArenaBytes + engine.SlabSize))}
		require.ErrorIs(t, cfg.Validate(), statestore.ErrInvalidArg)
	})
}

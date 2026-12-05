package devserver

import (
	"context"
	"fmt"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/execution/state"
	execstatestore "github.com/inngest/inngest/pkg/execution/state/statestore"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"go.uber.org/fx"
)

// defaultDevStatestoreArenaBytes caps the embedded devserver slab arena so
// local development does not reserve gigabytes of virtual memory.
const defaultDevStatestoreArenaBytes = 64 << 20

// newEmbeddedStatestoreRunService constructs a single-node in-process
// statestore cluster (1 Run shard + 1 Idem shard, RF=1) wrapped as an
// execution sv2.RunService and registers emb.Close on the Fx stop lifecycle.
// Because newRedisState runs before servicefx.Runner is constructed, Fx
// invokes emb.Close after all services have stopped.
func newEmbeddedStatestoreRunService(
	opts StartOpts,
	pauseDeleter state.PauseDeleter,
	log logger.Logger,
	lifecycle fx.Lifecycle,
) (sv2.RunService, error) {
	emb, err := cluster.NewEmbedded(context.Background(), cluster.EmbeddedConfig{
		DataDir: opts.StatestoreDir,
		KeyTTL:  consts.FunctionIdempotencyPeriod,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(defaultDevStatestoreArenaBytes),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("could not create embedded statestore cluster: %w", err)
	}

	lifecycle.Append(fx.StopHook(emb.Close))

	log.Info("using embedded statestore run service", "dir", opts.StatestoreDir)

	return execstatestore.New(emb.Client(), execstatestore.WithPauseDeleter(pauseDeleter)), nil
}

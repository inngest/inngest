package devserver

import (
	"context"
	"fmt"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/execution/state"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	execstatestore "github.com/inngest/inngest/pkg/experimental/statestore/adapters/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/logger"
	"go.uber.org/fx"
)

// defaultDevStatestoreArenaBytes caps the embedded devserver slab arena so
// local development does not reserve gigabytes of virtual memory.
const defaultDevStatestoreArenaBytes = 64 << 20

// newEmbeddedStatestoreRunService constructs a single-node in-process
// statestore cluster (1 Run shard + 1 Idem shard, RF=1) wrapped as an
// execution sv2.RunService and registers emb.Start/emb.Close on the Fx
// lifecycle so storage and background loops only open during OnStart.
func newEmbeddedStatestoreRunService(
	opts StartOpts,
	pauseDeleter state.PauseDeleter,
	log logger.Logger,
	lifecycle fx.Lifecycle,
) (sv2.RunService, error) {
	emb, err := cluster.NewEmbeddedStopped(cluster.EmbeddedConfig{
		DataDir: opts.StatestoreDir,
		KeyTTL:  consts.FunctionIdempotencyPeriod,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(defaultDevStatestoreArenaBytes),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("could not create embedded statestore cluster: %w", err)
	}

	lifecycle.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			if err := emb.Start(ctx); err != nil {
				return fmt.Errorf("could not start embedded statestore cluster: %w", err)
			}
			log.Info("using embedded statestore run service", "dir", opts.StatestoreDir)
			return nil
		},
		OnStop: func(context.Context) error {
			return emb.Close()
		},
	})

	return execstatestore.New(emb.Client(), execstatestore.WithPauseDeleter(pauseDeleter)), nil
}

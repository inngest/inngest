package devserver

import (
	"fmt"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/execution/state"
	execstatestore "github.com/inngest/inngest/pkg/execution/state/statestore"
	sv2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"go.uber.org/fx"
)

// defaultDevStatestoreArenaBytes caps the embedded devserver slab arena so
// local development does not reserve gigabytes of virtual memory.
const defaultDevStatestoreArenaBytes = 64 << 20

// newEmbeddedStatestoreRunService constructs a single-node embedded statestore
// engine wrapped as an execution sv2.RunService and registers eng.Close on the
// Fx stop lifecycle. Because newRedisState runs before servicefx.Runner is
// constructed, Fx invokes eng.Close after all services have stopped.
func newEmbeddedStatestoreRunService(
	opts StartOpts,
	pauseDeleter state.PauseDeleter,
	log logger.Logger,
	lifecycle fx.Lifecycle,
) (sv2.RunService, error) {
	engOpts := []engine.Option{
		engine.WithKeyTTL(consts.FunctionIdempotencyPeriod),
		engine.WithClaimTTL(consts.FunctionIdempotencyPeriod),
		engine.WithArenaBytes(defaultDevStatestoreArenaBytes),
	}
	if opts.StatestoreDir != "" {
		engOpts = append(engOpts, engine.WithDataDir(opts.StatestoreDir))
	}

	eng, err := engine.New(engOpts...)
	if err != nil {
		return nil, fmt.Errorf("could not create embedded statestore engine: %w", err)
	}

	lifecycle.Append(fx.StopHook(eng.Close))

	log.Info("using embedded statestore run service", "dir", opts.StatestoreDir)

	return execstatestore.NewEngineService(eng, execstatestore.WithPauseDeleter(pauseDeleter)), nil
}

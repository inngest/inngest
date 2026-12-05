package devserver

import (
	"context"
	"fmt"
	"net"

	"github.com/inngest/inngest/pkg/constraintapi/cluster"
	"github.com/inngest/inngest/pkg/constraintapi/cluster/clusterfx"
	"github.com/inngest/inngest/pkg/logger"
	"go.uber.org/fx"
)

const (
	// EnvInMemoryConstraintStore enables the in-process, loopback-only
	// in-memory constraint store (pkg/constraintapi/cluster) in place of the
	// Redis-backed constraint API.
	EnvInMemoryConstraintStore = "INNGEST_DEV_IN_MEMORY_CONSTRAINT_STORE"

	inMemoryConstraintStoreShards = 1
)

// newInMemoryConstraintAPI wires a single-node, loopback-only clusterfx.Store
// and a cluster.Client into the Fx lifecycle. Because newConstraintAPI runs
// before servicefx.Runner is constructed, its OnStart hook starts and waits for
// the store to become ready before queue/executor/connect start, and its OnStop
// hook closes the client and stops the store after those services stop.
func newInMemoryConstraintAPI(
	ctx context.Context,
	log logger.Logger,
	lifecycle fx.Lifecycle,
) (constraintAPI, error) {
	addrs, err := freeLoopbackAddrs(2)
	if err != nil {
		return constraintAPI{}, fmt.Errorf("could not allocate loopback ports for in-memory constraint store: %w", err)
	}

	cfg := clusterfx.Config{
		NamePrefix:      "devserver",
		Addr:            addrs[0],
		RaftAddr:        addrs[1],
		BootstrapExpect: 1,
		Shards:          inMemoryConstraintStoreShards,
		RF:              1,
		HealthAddr:      "",
		Metrics:         clusterfx.MetricsNone,
		LoopbackOnly:    true,
		SkipDrain:       true,
		Logger:          log.With("component", "constraint-store"),
	}

	store, err := clusterfx.NewStore(ctx, cfg)
	if err != nil {
		return constraintAPI{}, fmt.Errorf("could not create in-memory constraint store: %w", err)
	}

	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport: store.ClientTransport(),
		Seeds:     []string{cfg.Addr},
	})
	if err != nil {
		return constraintAPI{}, fmt.Errorf("could not create in-memory constraint store client: %w", err)
	}

	lifecycle.Append(fx.Hook{
		OnStart: func(startCtx context.Context) error {
			if err := store.Start(startCtx); err != nil {
				_ = client.Close()
				return fmt.Errorf("could not start in-memory constraint store: %w", err)
			}
			if err := store.WaitReady(startCtx); err != nil {
				_ = client.Close()
				_ = store.Stop(context.WithoutCancel(startCtx))
				return fmt.Errorf("in-memory constraint store did not become ready: %w", err)
			}
			log.Info("using in-memory constraint store",
				"env", EnvInMemoryConstraintStore,
				"addr", cfg.Addr,
				"raft_addr", cfg.RaftAddr,
				"shards", cfg.Shards,
			)
			return nil
		},
		OnStop: func(stopCtx context.Context) error {
			_ = client.Close()
			return store.Stop(stopCtx)
		},
	})

	return constraintAPI{
		Semaphores: client,
		Capacity:   client,
	}, nil
}

// validateInMemoryConstraintStore refuses the in-memory constraint store when
// the queue outlives the process.  the store keeps leases and semaphore
// capacities only in memory.  after a restart, queued items refer to leases
// that are gone, and limits set by an app sync read as zero until the app
// syncs again.  inngest start always persists, so it is refused too.
func validateInMemoryConstraintStore(enabled, persist bool, redisURI string) error {
	if !enabled {
		return nil
	}
	if persist || redisURI != "" {
		return fmt.Errorf("--constraintapi / %s works only with inngest dev without --persist.  the in-memory constraint store loses its leases and semaphore capacities on a restart, and a persisted queue keeps items that refer to them.  disable --constraintapi / unset %s, or run without --persist and without an external Redis", EnvInMemoryConstraintStore, EnvInMemoryConstraintStore)
	}
	return nil
}

// freeLoopbackAddrs returns n distinct ephemeral TCP addresses on 127.0.0.1.
func freeLoopbackAddrs(n int) ([]string, error) {
	lns := make([]net.Listener, 0, n)
	addrs := make([]string, 0, n)
	defer func() {
		for _, ln := range lns {
			_ = ln.Close()
		}
	}()

	for range n {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		lns = append(lns, ln)
		addrs = append(addrs, ln.Addr().String())
	}

	return addrs, nil
}

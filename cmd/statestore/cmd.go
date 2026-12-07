// Package statestore implements the CLI for running and operating a
// standalone State Store cluster node.
package statestore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/clusterfx"
	"github.com/urfave/cli/v3"
)

// envPrefix prefixes the environment variable source for every CLI flag.
const envPrefix = "STATE_STORE_"

// exitRemoved is the exit code returned when the node has been removed from
// the cluster routing table.
const exitRemoved = 3

func env(name string) cli.ValueSourceChain {
	return cli.EnvVars(envPrefix + name)
}

// Command returns the statestore CLI command (`inngest statestore`) and its
// subcommands.
func Command() *cli.Command {
	return &cli.Command{
		Name:  "statestore",
		Usage: "Run and operate the replicated State Store.",
		Flags: append([]cli.Flag{
			&cli.StringSliceFlag{
				Name:    "seeds",
				Sources: env("SEEDS"),
				Usage:   "Cluster RPC addresses (host:port) of voter coordinator nodes.",
			},
			&cli.StringFlag{
				Name:    "node-addr",
				Sources: cli.EnvVars(envPrefix+"NODE_ADDR", envPrefix+"ADDR"),
				Usage:   "Cluster RPC address (host:port) of a single node for status and debug commands.",
			},
			&cli.BoolFlag{
				Name:  "json",
				Usage: "Output command results as JSON.",
			},
		}, securityFlags()...),
		Commands: []*cli.Command{
			nodeCommand(),
			statusCommand(),
			debugCommand(),
		},
	}
}

const nodeDescription = `Runs one node of the replicated State Store.

Voter nodes embed a HashiCorp Raft control-plane coordinator on --raft-addr and
serve storage and replication RPCs on --bind-addr. Pass --join with
--bootstrap-expect to discover peers dynamically (via static addresses, DNS
A/AAAA, or DNS SRV), pass --peers on every voter to bootstrap a static
multi-node cluster, or omit both to bootstrap a single-node cluster. Non-voter
storage nodes omit --raft-addr and connect to voter nodes via --seeds.

The first SIGINT or SIGTERM drains primary shard ownership for at most
--drain-timeout before closing. A second signal aborts the drain immediately.

/health on --http-addr returns 200 while the node is alive. /ready returns 200
once the routing table is initialized, the node is registered, and all assigned
shards are mounted and healthy. With --metrics prometheus, /metrics serves
Prometheus metrics on --http-addr. JSON /debug/* inspection endpoints are also
served on --http-addr (unless --disable-debug-http is set) and require Bearer
or X-Statestore-Auth-Token authentication whenever --auth-token is configured.`

func nodeCommand() *cli.Command {
	return &cli.Command{
		Name:        "node",
		Usage:       "Run one node of the State Store.",
		Description: nodeDescription,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "node-id",
				Sources: env("NODE_ID"),
				Usage:   "Unique identifier for this node. Defaults to the system hostname.",
			},
			&cli.StringFlag{
				Name:    "az",
				Sources: env("AZ"),
				Usage:   "Availability zone advertised for placement diversity.",
			},
			&cli.StringSliceFlag{
				Name:    "shard-kinds",
				Sources: env("SHARD_KINDS"),
				Usage:   "Shard kinds this node accepts replicas of (run, idem, kv, queue). Empty accepts every kind.",
			},
			&cli.StringFlag{
				Name:     "bind-addr",
				Sources:  env("BIND_ADDR"),
				Required: true,
				Usage:    "TCP address to bind for cluster and client RPC traffic (e.g. 0.0.0.0:9001).",
			},
			&cli.StringFlag{
				Name:    "advertise-addr",
				Sources: env("ADVERTISE_ADDR"),
				Usage:   "Routable RPC address advertised to peers and clients. Defaults to the bound address.",
			},
			&cli.StringFlag{
				Name:    "raft-addr",
				Sources: env("RAFT_ADDR"),
				Usage:   "TCP address for the embedded Raft control-plane transport. Omit to run a non-voter node using --seeds.",
			},
			&cli.StringFlag{
				Name:    "http-addr",
				Value:   ":8080",
				Sources: env("HTTP_ADDR"),
				Usage:   "HTTP address serving /health, /ready, /metrics, and /debug/* (authenticated via --auth-token when set). Empty disables the HTTP server.",
			},
			&cli.BoolFlag{
				Name:    "disable-debug-http",
				Sources: env("DISABLE_DEBUG_HTTP"),
				Usage:   "Disable JSON /debug/* inspection endpoints on --http-addr.",
			},
			&cli.StringFlag{
				Name:      "data-dir",
				Sources:   env("DATA_DIR"),
				Required:  true,
				TakesFile: true,
				Usage:     "Root data directory for the shared WAL, shard storage, and Raft state.",
			},
			&cli.StringFlag{
				Name:      "wal-dir",
				Sources:   env("WAL_DIR"),
				TakesFile: true,
				Usage:     "Optional override directory for the node's shared WAL (defaults to <data-dir>/wal).",
			},
			&cli.StringSliceFlag{
				Name:    "join",
				Sources: env("JOIN"),
				Usage:   "Seed addresses (IP:port, DNS host:port, or DNS SRV name) for automatic Raft cluster discovery and joining.",
			},
			&cli.DurationFlag{
				Name:    "discovery-interval",
				Sources: env("DISCOVERY_INTERVAL"),
				Usage:   "Interval between seed discovery rounds while unclustered.",
			},
			&cli.DurationFlag{
				Name:    "discovery-timeout",
				Sources: env("DISCOVERY_TIMEOUT"),
				Usage:   "Timeout for each seed discovery and join RPC round.",
			},
			&cli.StringSliceFlag{
				Name:    "peers",
				Sources: env("PEERS"),
				Usage:   "Initial Raft voter peers in the form id=raftAddr@rpcAddr (or id=raftAddr@rpcAddr@az).",
			},
			&cli.IntFlag{
				Name:    "bootstrap-expect",
				Sources: env("BOOTSTRAP_EXPECT"),
				Usage:   "Number of live registered nodes required before auto-initializing shards. 0 defaults to peer count (or 1).",
			},
			&cli.BoolFlag{
				Name:    "no-bootstrap",
				Sources: env("NO_BOOTSTRAP"),
				Usage:   "Skip Raft bootstrap when joining an existing cluster.",
			},
			&cli.IntFlag{
				Name:    "shards",
				Value:   16,
				Sources: env("SHARDS"),
				Usage:   "Number of run-state shards to initialize on cluster bootstrap (defaults to 0 when --shard-kinds excludes run).",
			},
			&cli.IntFlag{
				Name:    "idem-shards",
				Value:   4,
				Sources: env("IDEM_SHARDS"),
				Usage:   "Number of idempotency shards to initialize on cluster bootstrap (defaults to 0 when --shard-kinds excludes idem).",
			},
			&cli.Int64Flag{
				Name:    "idem-pebble-cache-bytes",
				Value:   cluster.DefaultIdemPebbleCacheBytes,
				Sources: env("IDEM_PEBBLE_CACHE_BYTES"),
				Usage:   "Shared Pebble block cache size in bytes across disk-backed idempotency shards.",
			},
			&cli.IntFlag{
				Name:    "kv-shards",
				Value:   0,
				Sources: env("KV_SHARDS"),
				Usage:   "Number of KV shards to initialize on cluster bootstrap.",
			},
			&cli.Int64Flag{
				Name:    "kv-cache-bytes",
				Value:   cluster.DefaultKVCacheBytes,
				Sources: env("KV_CACHE_BYTES"),
				Usage:   "Shared Pebble block and memtable cache size in bytes across mounted KV shards and queue cold indexes (must cover kvReplicas*2*kv-memtable-bytes + queueReplicas*2*queue-cold-index-memtable-bytes + 256 MiB min block cache).",
			},
			&cli.IntFlag{
				Name:    "kv-memtable-bytes",
				Value:   cluster.DefaultKVMemTableBytes,
				Sources: env("KV_MEMTABLE_BYTES"),
				Usage:   "Per-shard Pebble memtable size in bytes for mounted KV shards (0 for default, or 1 MiB to < 4 GiB).",
			},
			&cli.IntFlag{
				Name:    "queue-shards",
				Value:   0,
				Sources: env("QUEUE_SHARDS"),
				Usage:   "Number of queue shards to initialize on cluster bootstrap.",
			},
			&cli.IntFlag{
				Name:    "queue-cold-index-memtable-bytes",
				Value:   cluster.DefaultQueueColdIndexMemTableBytes,
				Sources: env("QUEUE_COLD_INDEX_MEMTABLE_BYTES"),
				Usage:   "Per-shard Pebble memtable size in bytes for mounted queue cold indexes (0 for default, or 1 MiB to < 4 GiB).",
			},
			&cli.IntFlag{
				Name:    "claim-work-limit",
				Value:   0,
				Sources: env("CLAIM_WORK_LIMIT"),
				Usage:   "Node-wide limit on concurrent ClaimWork long-poll RPCs (0 defaults to 512).",
			},
			&cli.IntFlag{
				Name:    "rf",
				Sources: env("RF"),
				Usage:   "Per-shard replication factor (1, 2, or 3). 0 defaults to 2 for multi-node clusters and 1 for single-node.",
			},
			&cli.DurationFlag{
				Name:    "key-ttl",
				Value:   consts.FunctionIdempotencyPeriod,
				Sources: env("KEY_TTL"),
				Usage:   "Retention TTL for idempotency keys and tombstones (must be > 0).",
			},
			&cli.DurationFlag{
				Name:    "claim-ttl",
				Value:   consts.FunctionIdempotencyPeriod,
				Sources: env("CLAIM_TTL"),
				Usage:   "Deprecated (no-op): finalization claims are no longer persisted on run shards.",
			},
			&cli.IntFlag{
				Name:    "run-max-runs",
				Sources: env("RUN_MAX_RUNS"),
				Usage:   "Optional hard per-shard RunIndex ceiling in runs (0 is uncapped per shard, governed by --run-index-budget-bytes).",
			},
			&cli.IntFlag{
				Name:    "run-index-sprigs",
				Sources: env("RUN_INDEX_SPRIGS"),
				Usage:   "Number of lock-striped RunIndex sprigs per run shard (0 uses engine default).",
			},
			&cli.IntFlag{
				Name:    "run-arena-bytes",
				Sources: env("RUN_ARENA_BYTES"),
				Usage:   "Per-shard hot off-heap slab arena size in bytes (0 uses engine default).",
			},
			&cli.DurationFlag{
				Name:    "run-flush-age",
				Sources: env("RUN_FLUSH_AGE"),
				Usage:   "Age threshold before hot run records are flushed to cold storage (0 uses engine default).",
			},
			&cli.Float64Flag{
				Name:    "run-high-watermark",
				Sources: env("RUN_HIGH_WATERMARK"),
				Usage:   "Hot slab arena fill ratio [0, 1] triggering pressure flushes to cold storage (0 uses engine default).",
			},
			&cli.DurationFlag{
				Name:    "run-maint-interval",
				Sources: env("RUN_MAINT_INTERVAL"),
				Usage:   "Background maintenance interval for run shards (0 defaults to 5s; negative disables).",
			},
			&cli.Int64Flag{
				Name:    "run-index-budget-bytes",
				Sources: env("RUN_INDEX_BUDGET_BYTES"),
				Usage:   "Node-wide off-heap byte budget shared across mounted RunIndex tables (0 auto-derives 40% of cgroup/host RAM).",
			},
			&cli.DurationFlag{
				Name:    "report-interval",
				Sources: env("REPORT_INTERVAL"),
				Usage:   "Interval between node heartbeat reports to the coordinator leader.",
			},
			&cli.DurationFlag{
				Name:    "ack-timeout",
				Sources: env("ACK_TIMEOUT"),
				Usage:   "Replication follower acknowledgement timeout.",
			},
			&cli.DurationFlag{
				Name:    "drain-timeout",
				Value:   30 * time.Second,
				Sources: env("DRAIN_TIMEOUT"),
				Usage:   "Maximum time spent transferring primary shards on the first shutdown signal.",
			},
			&cli.DurationFlag{
				Name:    "lease-ttl",
				Sources: env("LEASE_TTL"),
				Usage:   "Monotonic primary lease duration configured during cluster initialization.",
			},
			&cli.DurationFlag{
				Name:    "max-drift",
				Sources: env("MAX_DRIFT"),
				Usage:   "Maximum monotonic clock-drift safety margin configured during cluster initialization.",
			},
			&cli.StringFlag{
				Name:    "metrics",
				Value:   clusterfx.MetricsPrometheus,
				Sources: env("METRICS"),
				Usage:   "Metrics exposition mode: prometheus, otlp, or none.",
			},
			&cli.DurationFlag{
				Name:    "metrics-interval",
				Sources: env("METRICS_INTERVAL"),
				Usage:   "Interval between periodic store and coordinator metrics collection.",
			},
			&cli.BoolFlag{
				Name:    "loopback-only",
				Sources: env("LOOPBACK_ONLY"),
				Usage:   "Restrict bind, advertise, Raft, HTTP, and peer connections to loopback addresses.",
			},
			&cli.BoolFlag{
				Name:    "pprof",
				Sources: env("PPROF"),
				Usage:   "Expose /debug/pprof handlers on --http-addr.",
			},
			&cli.BoolFlag{
				Name:    "skip-drain",
				Sources: env("SKIP_DRAIN"),
				Usage:   "Skip transferring primary shards during graceful shutdown.",
			},
			&cli.BoolFlag{
				Name:    "disable-lz4-wal",
				Sources: env("DISABLE_LZ4_WAL"),
				Usage:   "Disable LZ4 compression on the node's shared WAL.",
			},
			&cli.DurationFlag{
				Name:    "wal-delay",
				Sources: env("WAL_DELAY"),
				Usage:   "WAL group-commit linger delay (0 = immediate per-batch Fdatasync).",
			},
			&cli.IntFlag{
				Name:    "max-concurrent-catchups",
				Value:   cluster.DefaultMaxConcurrentCatchups,
				Sources: env("MAX_CONCURRENT_CATCHUPS"),
				Usage:   "Maximum number of shard replicas executing catchup concurrently on this node.",
			},
			&cli.IntFlag{
				Name:    "mount-concurrency",
				Sources: env("MOUNT_CONCURRENCY"),
				Usage:   "Maximum number of shards mounted concurrently during table reconciliation (0 uses default).",
			},
			&cli.IntFlag{
				Name:    "repl-max-in-flight",
				Value:   cluster.DefaultNodeReplMaxInFlightBatches,
				Sources: env("REPL_MAX_IN_FLIGHT"),
				Usage:   "Maximum concurrent in-flight Control-lane replication batches per (shard, peer).",
			},
			&cli.IntFlag{
				Name:    "repl-max-in-flight-bulk",
				Value:   cluster.DefaultNodeReplMaxInFlightBulkBatches,
				Sources: env("REPL_MAX_IN_FLIGHT_BULK"),
				Usage:   "Maximum concurrent in-flight Bulk-lane replication batches per (shard, peer).",
			},
			&cli.IntFlag{
				Name:    "repl-max-in-flight-bytes",
				Sources: env("REPL_MAX_IN_FLIGHT_BYTES"),
				Usage:   "Maximum in-flight replication bytes per (shard, peer) (0 auto-scales from host/cgroup RAM).",
			},
			&cli.IntFlag{
				Name:    "repl-max-bulk-batch-bytes",
				Value:   cluster.DefaultReplMaxBulkBatchBytes,
				Sources: env("REPL_MAX_BULK_BATCH_BYTES"),
				Usage:   "Maximum encoded bulk replication batch size in bytes when coalescing large records.",
			},
		},
		Action: runNode,
	}
}

func runNode(ctx context.Context, cmd *cli.Command) error {
	cfg, err := nodeConfig(ctx, cmd)
	if err != nil {
		return err
	}
	return exitCode(clusterfx.Run(ctx, cfg))
}

func nodeConfig(ctx context.Context, cmd *cli.Command) (clusterfx.Config, error) {
	logr := logger.StdlibLogger(ctx)

	nodeID := cmd.String("node-id")
	if nodeID == "" {
		host, _ := os.Hostname()
		if host == "" {
			host = "node"
		}
		nodeID = host
	}

	peers, err := parsePeers(cmd.StringSlice("peers"))
	if err != nil {
		return clusterfx.Config{}, cli.Exit(err.Error(), 2)
	}

	shardKinds, err := parseShardKinds(cmd.StringSlice("shard-kinds"))
	if err != nil {
		return clusterfx.Config{}, cli.Exit(err.Error(), 2)
	}

	authToken, err := readAuthToken(cmd)
	if err != nil {
		return clusterfx.Config{}, err
	}

	tlsCfg, err := readNodeTLS(cmd, logr.With("component", "tls"))
	if err != nil {
		return clusterfx.Config{}, err
	}

	// When --shard-kinds restricts a node away from run or idem shards, do not
	// apply the built-in non-zero defaults for those kinds unless explicitly
	// set via flag or environment variable. Keep the default idem-shards when
	// run shards are still enabled so Run clusters always bootstrap Idem shards.
	shardCount := cmd.Int("shards")
	if !cmd.IsSet("shards") && !shardKinds.Accepts(cluster.ShardKindRun) {
		shardCount = 0
	}
	idemShardCount := cmd.Int("idem-shards")
	if !cmd.IsSet("idem-shards") && !shardKinds.Accepts(cluster.ShardKindIdem) && shardCount == 0 {
		idemShardCount = 0
	}

	cfg := clusterfx.Config{
		NodeID:            nodeID,
		AZ:                cmd.String("az"),
		ShardKinds:        shardKinds,
		BindAddr:          cmd.String("bind-addr"),
		AdvertiseAddr:     cmd.String("advertise-addr"),
		RaftAddr:          cmd.String("raft-addr"),
		HTTPAddr:          cmd.String("http-addr"),
		DisableDebugHTTP:  cmd.Bool("disable-debug-http"),
		Pprof:             cmd.Bool("pprof"),
		Metrics:           cmd.String("metrics"),
		DataDir:           cmd.String("data-dir"),
		WALDir:            cmd.String("wal-dir"),
		Seeds:             cmd.StringSlice("seeds"),
		Join:              cmd.StringSlice("join"),
		DiscoveryInterval: cmd.Duration("discovery-interval"),
		DiscoveryTimeout:  cmd.Duration("discovery-timeout"),
		Peers:             peers,
		NoBootstrap:       cmd.Bool("no-bootstrap"),
		ShardCount:                  shardCount,
		IdemShardCount:              idemShardCount,
		IdemPebbleCacheBytes:        cmd.Int64("idem-pebble-cache-bytes"),
		KVShardCount:                cmd.Int("kv-shards"),
		KVCacheBytes:                cmd.Int64("kv-cache-bytes"),
		KVMemTableBytes:             cmd.Int("kv-memtable-bytes"),
		QueueShardCount:             cmd.Int("queue-shards"),
		QueueColdIndexMemTableBytes: cmd.Int("queue-cold-index-memtable-bytes"),
		ClaimWorkLimit:              cmd.Int("claim-work-limit"),
		ReplicationFactor: cmd.Int("rf"),
		BootstrapExpect:   cmd.Int("bootstrap-expect"),
		KeyTTL:              cmd.Duration("key-ttl"),
		ClaimTTL:            cmd.Duration("claim-ttl"),
		RunMaxRuns:          cmd.Int("run-max-runs"),
		RunIndexSprigs:      cmd.Int("run-index-sprigs"),
		RunArenaBytes:       cmd.Int("run-arena-bytes"),
		RunFlushAge:         cmd.Duration("run-flush-age"),
		RunHighWaterMark:    cmd.Float64("run-high-watermark"),
		RunMaintInterval:    cmd.Duration("run-maint-interval"),
		RunIndexBudgetBytes: cmd.Int64("run-index-budget-bytes"),
		ReportInterval:    cmd.Duration("report-interval"),
		AckTimeout:        cmd.Duration("ack-timeout"),
		DrainTimeout:      cmd.Duration("drain-timeout"),
		LeaseTTL:          cmd.Duration("lease-ttl"),
		MaxDrift:          cmd.Duration("max-drift"),
		MetricsInterval:       cmd.Duration("metrics-interval"),
		DisableLZ4WAL:         cmd.Bool("disable-lz4-wal"),
		WALDelay:              cmd.Duration("wal-delay"),
		MaxConcurrentCatchups:      cmd.Int("max-concurrent-catchups"),
		MountConcurrency:           cmd.Int("mount-concurrency"),
		ReplMaxInFlightBatches:     cmd.Int("repl-max-in-flight"),
		ReplMaxInFlightBulkBatches: cmd.Int("repl-max-in-flight-bulk"),
		ReplMaxInFlightBytes:       cmd.Int("repl-max-in-flight-bytes"),
		ReplMaxBulkBatchBytes:      cmd.Int("repl-max-bulk-batch-bytes"),
		SkipDrain:                  cmd.Bool("skip-drain"),
		AuthToken:         authToken,
		ServerTLS:         tlsCfg.server,
		ClientTLS:         tlsCfg.client,
		RaftServerTLS:     tlsCfg.raftServer,
		RaftClientTLS:     tlsCfg.raftClient,
		LoopbackOnly:      cmd.Bool("loopback-only"),
		Logger:            logr,
	}
	if err := cfg.Validate(); err != nil {
		return clusterfx.Config{}, cli.Exit(err.Error(), 2)
	}
	return cfg, nil
}

// parseShardKinds parses the --shard-kinds names into the set that the node
// registers.  no names give the zero value, which accepts every kind.
func parseShardKinds(names []string) (cluster.ShardKindSet, error) {
	kinds := make([]cluster.ShardKind, 0, len(names))
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		kind, err := cluster.ParseShardKind(name)
		if err != nil {
			return 0, fmt.Errorf("invalid --shard-kinds entry %q: %w", raw, err)
		}
		kinds = append(kinds, kind)
	}
	return cluster.NewShardKindSet(kinds...), nil
}

// parsePeers parses peer specifications of the form:
//
//	id=raftAddr
//	id=raftAddr@rpcAddr
//	id=raftAddr@rpcAddr@az
func parsePeers(specs []string) ([]clusterfx.PeerConfig, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	peers := make([]clusterfx.PeerConfig, 0, len(specs))
	seen := make(map[string]bool, len(specs))
	for _, raw := range specs {
		spec := strings.TrimSpace(raw)
		if spec == "" {
			continue
		}
		id, rest, ok := strings.Cut(spec, "=")
		id = strings.TrimSpace(id)
		rest = strings.TrimSpace(rest)
		if !ok || id == "" || rest == "" {
			return nil, fmt.Errorf("invalid --peers entry %q: expected id=raftAddr[@rpcAddr[@az]]", raw)
		}
		if seen[id] {
			return nil, fmt.Errorf("duplicate peer ID %q in --peers", id)
		}
		seen[id] = true

		parts := strings.Split(rest, "@")
		if len(parts) > 3 {
			return nil, fmt.Errorf("invalid --peers entry %q: too many '@' segments", raw)
		}
		raftAddr := strings.TrimSpace(parts[0])
		if raftAddr == "" {
			return nil, fmt.Errorf("invalid --peers entry %q: empty raft address", raw)
		}
		var rpcAddr, az string
		if len(parts) >= 2 {
			rpcAddr = strings.TrimSpace(parts[1])
		}
		if len(parts) == 3 {
			az = strings.TrimSpace(parts[2])
		}
		peers = append(peers, clusterfx.PeerConfig{
			ID:       id,
			RaftAddr: raftAddr,
			Addr:     rpcAddr,
			AZ:       az,
			Voter:    true,
		})
	}
	return peers, nil
}

func exitCode(err error) error {
	if errors.Is(err, clusterfx.ErrRemoved) {
		return cli.Exit(err.Error(), exitRemoved)
	}
	return err
}

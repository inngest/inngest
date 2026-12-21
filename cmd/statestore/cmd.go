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
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/clusterfx"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/logger"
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
				Usage:   "Cluster RPC address (host:port) of a single node for status, debug, and admin commands.",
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
			adminCommand(),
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

The first SIGINT or SIGTERM checkpoints shards while replication continues,
then drains primary ownership. Both steps share --drain-timeout.
A second signal cancels both steps.

/health on --http-addr returns 200 while the node is alive and its shared WAL
is healthy. /ready returns 200 once the routing table is initialized, the node
is registered, and all assigned shards are mounted and healthy. With --metrics
prometheus, /metrics serves Prometheus metrics on --http-addr. JSON /debug/*
inspection endpoints are also served on --http-addr (unless --disable-debug-http
is set); when cluster auth is enabled, plain-HTTP /debug/* is disabled unless a
distinct --debug-auth-token-file (or STATE_STORE_DEBUG_AUTH_TOKEN) is configured,
in which case plain-HTTP /debug/* is loopback-only and requires that token
(never accepting the cluster auth token in cleartext). Use 'inngest statestore
debug' over TLS RPC for remote inspection.`

const (
	catCore          = "Core"
	catCluster       = "Cluster & Shards"
	catSecurity      = "Security"
	catObservability = "Observability & Lifecycle"
	catMemoryDisk    = "Memory & Disk"
	catAdvanced      = "Advanced"
)

func nodeCommand() *cli.Command {
	return &cli.Command{
		Name:        "node",
		Usage:       "Run one node of the State Store.",
		Description: nodeDescription,
		Flags: []cli.Flag{
			// Core
			&cli.StringFlag{
				Name:     "node-id",
				Category: catCore,
				Sources:  env("NODE_ID"),
				Usage:    "Unique identifier for this node. Defaults to the system hostname.",
			},
			&cli.StringFlag{
				Name:     "az",
				Category: catCore,
				Sources:  env("AZ"),
				Usage:    "Availability zone advertised for placement diversity.",
			},
			&cli.StringFlag{
				Name:     "bind-addr",
				Category: catCore,
				Sources:  env("BIND_ADDR"),
				Required: true,
				Usage:    "TCP address to bind for cluster and client RPC traffic (e.g. 0.0.0.0:9001).",
			},
			&cli.StringFlag{
				Name:     "advertise-addr",
				Category: catCore,
				Sources:  env("ADVERTISE_ADDR"),
				Usage:    "Routable RPC address advertised to peers and clients. Defaults to the bound address.",
			},
			&cli.StringFlag{
				Name:     "raft-addr",
				Category: catCore,
				Sources:  env("RAFT_ADDR"),
				Usage:    "TCP address for the embedded Raft control-plane transport. Omit to run a non-voter node using --seeds.",
			},
			&cli.StringFlag{
				Name:     "raft-advertise-addr",
				Category: catCore,
				Sources:  env("RAFT_ADVERTISE_ADDR"),
				Usage:    "Routable Raft TCP address advertised to peers. Defaults to --raft-addr.",
			},
			&cli.StringFlag{
				Name:     "http-addr",
				Category: catCore,
				Value:    ":8080",
				Sources:  env("HTTP_ADDR"),
				Usage:    "HTTP address serving /health, /ready, /metrics, and /debug/*. Empty disables the HTTP server.",
			},
			&cli.StringFlag{
				Name:      "data-dir",
				Category:  catCore,
				Sources:   env("DATA_DIR"),
				Required:  true,
				TakesFile: true,
				Usage:     "Root data directory for the shared WAL, shard storage, and Raft state.",
			},
			&cli.StringFlag{
				Name:      "wal-dir",
				Category:  catCore,
				Sources:   env("WAL_DIR"),
				TakesFile: true,
				Usage:     "Directory for all WAL stripes (defaults to <data-dir>/wal).",
			},

			// Cluster & Shards
			&cli.StringSliceFlag{
				Name:     "shard-kinds",
				Category: catCluster,
				Sources:  env("SHARD_KINDS"),
				Usage:    "Shard kinds this node accepts replicas of (run, idem, kv, queue). Empty accepts every kind.",
			},
			&cli.StringSliceFlag{
				Name:     "join",
				Category: catCluster,
				Sources:  env("JOIN"),
				Usage:    "Seed addresses (IP:port, DNS host:port, or DNS SRV name) for automatic Raft cluster discovery and joining.",
			},
			&cli.StringSliceFlag{
				Name:     "peers",
				Category: catCluster,
				Sources:  env("PEERS"),
				Usage:    "Initial Raft voter peers in the form id=raftAddr@rpcAddr (or id=raftAddr@rpcAddr@az).",
			},
			&cli.IntFlag{
				Name:     "bootstrap-expect",
				Category: catCluster,
				Sources:  env("BOOTSTRAP_EXPECT"),
				Usage:    "Number of live registered nodes required before auto-initializing shards. 0 defaults to peer count (or 1).",
			},
			&cli.BoolFlag{
				Name:     "no-bootstrap",
				Category: catCluster,
				Sources:  env("NO_BOOTSTRAP"),
				Usage:    "Skip Raft bootstrap when joining an existing cluster.",
			},
			&cli.IntFlag{
				Name:     "shards",
				Category: catCluster,
				Value:    16,
				Sources:  env("SHARDS"),
				Usage:    "Number of run-state shards to initialize on cluster bootstrap (defaults to 0 when --shard-kinds excludes run).",
			},
			&cli.IntFlag{
				Name:     "idem-shards",
				Category: catCluster,
				Value:    4,
				Sources:  env("IDEM_SHARDS"),
				Usage:    "Number of idempotency shards to initialize on cluster bootstrap (defaults to 0 when --shard-kinds excludes idem).",
			},
			&cli.IntFlag{
				Name:     "kv-shards",
				Category: catCluster,
				Value:    0,
				Sources:  env("KV_SHARDS"),
				Usage:    "Number of KV shards to initialize on cluster bootstrap.",
			},
			&cli.IntFlag{
				Name:     "queue-shards",
				Category: catCluster,
				Value:    0,
				Sources:  env("QUEUE_SHARDS"),
				Usage:    "Number of queue shards to initialize on cluster bootstrap.",
			},
			&cli.IntFlag{
				Name:     "queue-partitions",
				Category: catCluster,
				Value:    0,
				Sources:  env("QUEUE_PARTITIONS"),
				Usage:    "Number of logical Queue partitions to initialize on cluster bootstrap (0 uses default; when > 0, must be >= --queue-shards).",
			},
			&cli.IntFlag{
				Name:     "rf",
				Category: catCluster,
				Sources:  env("RF"),
				Usage:    "Per-shard replication factor (1, 2, or 3). 0 defaults to 2 for multi-node clusters and 1 for single-node.",
			},
			&cli.DurationFlag{
				Name:     "key-ttl",
				Category: catCluster,
				Value:    consts.FunctionIdempotencyPeriod,
				Sources:  env("KEY_TTL"),
				Usage:    "Retention TTL for idempotency keys and tombstones (must be > 0).",
			},

			// Security
			&cli.StringFlag{
				Name:      "accepted-auth-tokens-file",
				Category:  catSecurity,
				Sources:   env("ACCEPTED_AUTH_TOKENS_FILE"),
				TakesFile: true,
				Usage:     "File with additional cluster auth tokens accepted for zero-downtime rotation, one per line. Preferred over --accepted-auth-tokens.",
			},
			&cli.StringFlag{
				Name:     "accepted-auth-tokens",
				Category: catSecurity,
				Sources:  env("ACCEPTED_AUTH_TOKENS"),
				Usage:    "Comma- or newline-separated additional cluster auth tokens accepted for rotation. Prefer --accepted-auth-tokens-file so secrets do not appear in process listings.",
			},
			&cli.StringFlag{
				Name:      "debug-auth-token-file",
				Category:  catSecurity,
				Sources:   env("DEBUG_AUTH_TOKEN_FILE"),
				TakesFile: true,
				Usage:     "File containing a dedicated auth token for HTTP /debug/* endpoints. " + debugAuthTokenEnv + " sets the token directly.",
			},
			&cli.BoolFlag{
				Name:     "loopback-only",
				Category: catSecurity,
				Sources:  env("LOOPBACK_ONLY"),
				Usage:    "Restrict bind, advertise, Raft, HTTP, and peer connections to loopback addresses.",
			},

			// Observability & Lifecycle
			&cli.StringFlag{
				Name:     "metrics",
				Category: catObservability,
				Value:    clusterfx.MetricsPrometheus,
				Sources:  env("METRICS"),
				Usage:    "Metrics exposition mode: prometheus, otlp, or none.",
			},
			&cli.DurationFlag{
				Name:     "metrics-interval",
				Category: catObservability,
				Sources:  env("METRICS_INTERVAL"),
				Usage:    "Interval between periodic store and coordinator metrics collection.",
			},
			&cli.BoolFlag{
				Name:     "disable-debug-http",
				Category: catObservability,
				Sources:  env("DISABLE_DEBUG_HTTP"),
				Usage:    "Disable JSON /debug/* inspection endpoints on --http-addr.",
			},
			&cli.BoolFlag{
				Name:     "pprof",
				Category: catObservability,
				Sources:  env("PPROF"),
				Usage:    "Expose /debug/pprof handlers on --http-addr.",
			},
			&cli.DurationFlag{
				Name:     "drain-timeout",
				Category: catObservability,
				Value:    30 * time.Second,
				Sources:  env("DRAIN_TIMEOUT"),
				Usage:    "Time budget for checkpointing and transferring primary shards on the first shutdown signal.",
			},
			&cli.BoolFlag{
				Name:     "skip-drain",
				Category: catObservability,
				Sources:  env("SKIP_DRAIN"),
				Usage:    "Skip checkpointing and primary transfers during graceful shutdown.",
			},

			// Memory & Disk
			&cli.BoolFlag{
				Name:     "disable-dynamic-gomemlimit",
				Category: catMemoryDisk,
				Sources:  env("DISABLE_DYNAMIC_GOMEMLIMIT"),
				Usage:    "Keep the startup Go memory limit fixed. An explicit GOMEMLIMIT always takes precedence.",
			},
			&cli.Int64Flag{
				Name:     "node-memory-total-bytes",
				Category: catMemoryDisk,
				Sources:  env("NODE_MEMORY_TOTAL_BYTES"),
				Usage:    "Override detected host/cgroup RAM limit in bytes for node memory budget planning (0 auto-detects).",
			},
			&cli.Int64Flag{
				Name:     "node-run-arena-budget-bytes",
				Category: catMemoryDisk,
				Sources:  env("NODE_RUN_ARENA_BUDGET_BYTES"),
				Usage:    "Node-wide off-heap Run slab arena budget in bytes dynamically divided across mounted Run shards (0 auto-derives).",
			},
			&cli.Int64Flag{
				Name:     "node-queue-arena-budget-bytes",
				Category: catMemoryDisk,
				Sources:  env("NODE_QUEUE_ARENA_BUDGET_BYTES"),
				Usage:    "Node-wide off-heap Queue arena budget in bytes dynamically divided across mounted Queue shards (0 auto-derives).",
			},
			&cli.Int64Flag{
				Name:     "node-tail-budget-bytes",
				Category: catMemoryDisk,
				Sources:  env("NODE_TAIL_BUDGET_BYTES"),
				Usage:    "Node-wide replication tail ring budget in bytes dynamically divided across mounted shards (0 auto-derives).",
			},
			&cli.Int64Flag{
				Name:     "node-staging-budget-bytes",
				Category: catMemoryDisk,
				Sources:  env("NODE_STAGING_BUDGET_BYTES"),
				Usage:    "Node-wide WAL staging/overlay budget in bytes dynamically divided across mounted shards (0 auto-derives).",
			},
			&cli.Int64Flag{
				Name:     "run-index-budget-bytes",
				Category: catMemoryDisk,
				Sources:  env("RUN_INDEX_BUDGET_BYTES"),
				Usage:    "Node-wide off-heap byte budget shared across mounted RunIndex tables (0 auto-derives from cgroup/host RAM).",
			},
			&cli.IntFlag{
				Name:     "pebble-max-concurrent-compactions",
				Category: catMemoryDisk,
				Sources:  env("PEBBLE_MAX_CONCURRENT_COMPACTIONS"),
				Value:    cluster.DefaultPebbleMaxConcurrentCompactions,
				Usage:    "Maximum concurrent Pebble compactions scheduled across KV, Idem and ColdIndex on this node. Zero uses the default.",
			},
			&cli.IntFlag{
				Name:     "pebble-target-byte-deletion-rate",
				Category: catMemoryDisk,
				Sources:  env("PEBBLE_TARGET_BYTE_DELETION_RATE"),
				Usage:    "Target bytes per second for obsolete SST file deletions per Pebble DB. Zero disables pacing.",
			},
			&cli.Int64Flag{
				Name:     "idem-pebble-cache-bytes",
				Category: catMemoryDisk,
				Sources:  env("IDEM_PEBBLE_CACHE_BYTES"),
				Usage:    "Shared Pebble cache size in bytes for disk-backed idempotency shards. 0 sizes the cache automatically with a 128 MiB minimum.",
			},
			&cli.IntFlag{
				Name:     "kv-pebble-pool-dbs",
				Category: catMemoryDisk,
				Sources:  env("KV_PEBBLE_POOL_DBS"),
				Usage:    fmt.Sprintf("Number of Pebble DB instances in the node-wide KV pebblepool (0 defaults to %d; range 1..%d).", pebblepool.DefaultKVNumDBs, pebblepool.MaxNumDBs),
			},
			&cli.Int64Flag{
				Name:     "kv-cache-bytes",
				Category: catMemoryDisk,
				Sources:  env("KV_CACHE_BYTES"),
				Usage:    "Shared Pebble cache size in bytes for KV shards and queue cold indexes. 0 sizes the cache automatically with a 1 GiB minimum. Must cover kvPoolDBs*4*kv-memtable-bytes + queueReplicas*2*queue-cold-index-memtable-bytes + 256 MiB for blocks.",
			},
			&cli.IntFlag{
				Name:     "kv-memtable-bytes",
				Category: catMemoryDisk,
				Value:    cluster.DefaultKVMemTableBytes,
				Sources:  env("KV_MEMTABLE_BYTES"),
				Usage:    "Per-shard Pebble memtable size in bytes for mounted KV shards (0 for default, or 1 MiB to < 4 GiB).",
			},
			&cli.BoolFlag{
				Name:     "queue-v2",
				Category: catMemoryDisk,
				Sources:  env("QUEUE_V2"),
				Usage:    "Enable Queue v2 storage engine (QueueGroup, shared pebblepool-queue, node-wide ElasticArenaBudget, and shared coldlog ReadBufferPool).",
			},
			&cli.IntFlag{
				Name:     "queue-pebble-pool-dbs",
				Category: catMemoryDisk,
				Sources:  env("QUEUE_PEBBLE_POOL_DBS"),
				Usage:    fmt.Sprintf("Number of Pebble DB instances in the node-wide Queue v2 pebblepool (0 defaults to %d; range 1..%d).", pebblepool.DefaultQueueNumDBs, pebblepool.MaxNumDBs),
			},
			&cli.IntFlag{
				Name:     "queue-max-segments-per-sst",
				Category: catMemoryDisk,
				Sources:  env("QUEUE_MAX_SEGMENTS_PER_SST"),
				Usage:    fmt.Sprintf("Queue v2 coldstore sealed coldlog segment fan-in threshold per SST flush (0 defaults to %d).", cluster.DefaultQueueMaxSegmentsPerSST),
			},
			&cli.Int64Flag{
				Name:     "queue-direct-cold-lead-ms",
				Category: catMemoryDisk,
				Sources:  env("QUEUE_DIRECT_COLD_LEAD_MS"),
				Usage:    fmt.Sprintf("Queue v2 far-future scheduling lead time in milliseconds for direct-to-cold enqueue routing (0 defaults to %d).", cluster.DefaultQueueDirectColdLeadMS),
			},
			&cli.Int64Flag{
				Name:     "queue-max-sst-due-span-ms",
				Category: catMemoryDisk,
				Sources:  env("QUEUE_MAX_SST_DUE_SPAN_MS"),
				Usage:    fmt.Sprintf("Queue v2 coldstore due-timestamp span in milliseconds triggering an SST flush (0 defaults to %d).", cluster.DefaultQueueMaxSSTDueSpanMS),
			},
			&cli.Int64Flag{
				Name:     "queue-coldlog-segment-bytes",
				Category: catMemoryDisk,
				Sources:  env("QUEUE_COLDLOG_SEGMENT_BYTES"),
				Usage:    fmt.Sprintf("Queue v2 coldlog target segment size in bytes (0 defaults to %d).", cluster.DefaultQueueColdLogSegmentBytes),
			},
			&cli.DurationFlag{
				Name:     "queue-coldlog-seal-idle-age",
				Category: catMemoryDisk,
				Sources:  env("QUEUE_COLDLOG_SEAL_IDLE_AGE"),
				Usage:    fmt.Sprintf("Queue v2 idle age before periodic maintenance seals an active coldlog segment (0 defaults to %s).", cluster.DefaultQueueColdLogSealIdleAge),
			},
			&cli.Int64Flag{
				Name:     "queue-read-pool-max-bytes",
				Category: catMemoryDisk,
				Sources:  env("QUEUE_READ_POOL_MAX_BYTES"),
				Usage:    fmt.Sprintf("Queue v2 node-wide coldlog ReadBufferPool cap in bytes (0 defaults to %d).", cluster.DefaultQueueReadPoolMaxBytes),
			},
			&cli.Int64Flag{
				Name:     "queue-read-pool-max-tenant-bytes",
				Category: catMemoryDisk,
				Sources:  env("QUEUE_READ_POOL_MAX_TENANT_BYTES"),
				Usage:    fmt.Sprintf("Queue v2 per-tenant coldlog ReadBufferPool cap in bytes (0 defaults to %d).", cluster.DefaultQueueReadPoolMaxTenantBytes),
			},
			&cli.IntFlag{
				Name:     "queue-cold-index-memtable-bytes",
				Category: catMemoryDisk,
				Value:    cluster.DefaultQueueColdIndexMemTableBytes,
				Sources:  env("QUEUE_COLD_INDEX_MEMTABLE_BYTES"),
				Usage:    "Per-shard Pebble memtable size in bytes for mounted queue cold indexes (0 for default, or 1 MiB to < 4 GiB).",
			},
			&cli.Int64Flag{
				Name:     "queue-arena-max-bytes",
				Category: catMemoryDisk,
				Sources:  env("QUEUE_ARENA_MAX_BYTES"),
				Usage:    "Per-shard off-heap queue user-data arena cap in bytes (0 defaults to 1 GiB; negative disables cap).",
			},
			&cli.Int64Flag{
				Name:     "wal-max-pending-bytes",
				Category: catMemoryDisk,
				Sources:  env("WAL_MAX_PENDING_BYTES"),
				Usage:    "Maximum buffered, unflushed shared WAL bytes before primary writes reject with OverloadWALPending (0 defaults to 64 MiB; negative disables).",
			},
			&cli.BoolFlag{
				Name:     "disable-disk-admission",
				Category: catMemoryDisk,
				Sources:  env("DISABLE_DISK_ADMISSION"),
				Usage:    "Disable disk-space write admission checks on the shared WAL filesystem.",
			},
			&cli.Uint64Flag{
				Name:     "min-free-disk-bytes",
				Category: catMemoryDisk,
				Sources:  env("MIN_FREE_DISK_BYTES"),
				Usage:    "Minimum free disk bytes required on the WAL filesystem before primary writes reject with OverloadDiskFull (0 defaults to max(2 GiB, 2*WALSegmentBytes)).",
			},
			&cli.IntFlag{
				Name:     "disk-reject-used-pct",
				Category: catMemoryDisk,
				Sources:  env("DISK_REJECT_USED_PCT"),
				Usage:    "Disk usage percentage [2..99] at which primary writes reject with OverloadDiskFull (0 defaults to 90).",
			},
			&cli.IntFlag{
				Name:     "disk-recover-used-pct",
				Category: catMemoryDisk,
				Sources:  env("DISK_RECOVER_USED_PCT"),
				Usage:    "Disk usage percentage (< --disk-reject-used-pct) below which OverloadDiskFull clears (0 defaults to 85).",
			},
			&cli.DurationFlag{
				Name:     "disk-probe-interval",
				Category: catMemoryDisk,
				Sources:  env("DISK_PROBE_INTERVAL"),
				Usage:    "Background probe interval for refreshing shared WAL disk space (0 defaults to 500ms).",
			},

			// Advanced
			&cli.DurationFlag{
				Name:     "discovery-interval",
				Category: catAdvanced,
				Sources:  env("DISCOVERY_INTERVAL"),
				Usage:    "Interval between seed discovery rounds while unclustered.",
			},
			&cli.DurationFlag{
				Name:     "discovery-timeout",
				Category: catAdvanced,
				Sources:  env("DISCOVERY_TIMEOUT"),
				Usage:    "Timeout for each seed discovery and join RPC round.",
			},
			&cli.DurationFlag{
				Name:     "voter-replace-after",
				Category: catAdvanced,
				Sources:  env("VOTER_REPLACE_AFTER"),
				Usage:    "How long a dead or draining non-leader Raft voter waits before automatic replacement (0 defaults to 5m).",
			},
			&cli.BoolFlag{
				Name:     "disable-auto-voter-replace",
				Category: catAdvanced,
				Sources:  env("DISABLE_AUTO_VOTER_REPLACE"),
				Usage:    "Disable leader-driven automatic dead-voter replacement and 2-voter quorum recovery.",
			},
			&cli.DurationFlag{
				Name:     "report-interval",
				Category: catAdvanced,
				Sources:  env("REPORT_INTERVAL"),
				Usage:    "Interval between node heartbeat reports to the coordinator leader.",
			},
			&cli.DurationFlag{
				Name:     "ack-timeout",
				Category: catAdvanced,
				Sources:  env("ACK_TIMEOUT"),
				Usage:    "Replication follower acknowledgement timeout.",
			},
			&cli.DurationFlag{
				Name:     "lease-ttl",
				Category: catAdvanced,
				Sources:  env("LEASE_TTL"),
				Usage:    "Monotonic primary lease duration configured during cluster initialization.",
			},
			&cli.DurationFlag{
				Name:     "max-drift",
				Category: catAdvanced,
				Sources:  env("MAX_DRIFT"),
				Usage:    "Maximum monotonic clock-drift safety margin configured during cluster initialization.",
			},
			&cli.IntFlag{
				Name:     "run-max-runs",
				Category: catAdvanced,
				Sources:  env("RUN_MAX_RUNS"),
				Usage:    "Optional hard per-shard RunIndex ceiling in runs (0 is uncapped per shard, governed by --run-index-budget-bytes).",
			},
			&cli.IntFlag{
				Name:     "run-index-sprigs",
				Category: catAdvanced,
				Sources:  env("RUN_INDEX_SPRIGS"),
				Usage:    "Number of lock-striped RunIndex sprigs per run shard (0 uses engine default).",
			},
			&cli.IntFlag{
				Name:     "run-arena-bytes",
				Category: catAdvanced,
				Sources:  env("RUN_ARENA_BYTES"),
				Usage:    "Per-shard hot off-heap slab arena size in bytes (0 uses engine default).",
			},
			&cli.DurationFlag{
				Name:     "run-flush-age",
				Category: catAdvanced,
				Sources:  env("RUN_FLUSH_AGE"),
				Usage:    "Age threshold before hot run records are flushed to cold storage (0 uses engine default).",
			},
			&cli.Float64Flag{
				Name:     "run-high-watermark",
				Category: catAdvanced,
				Sources:  env("RUN_HIGH_WATERMARK"),
				Usage:    "Hot slab arena fill ratio [0, 1] triggering pressure flushes to cold storage (0 uses engine default).",
			},
			&cli.DurationFlag{
				Name:     "run-maint-interval",
				Category: catAdvanced,
				Sources:  env("RUN_MAINT_INTERVAL"),
				Usage:    "Background maintenance interval for run shards (0 defaults to 5s; negative disables).",
			},
			&cli.IntFlag{
				Name:     "queue-ready-hub-max-entries",
				Category: catAdvanced,
				Sources:  env("QUEUE_READY_HUB_MAX_ENTRIES"),
				Usage:    "Maximum ready+deferred entries across mounted queue shard ReadyHubs (0 defaults to 500000).",
			},
			&cli.IntFlag{
				Name:     "queue-ready-hub-max-entries-per-scope",
				Category: catAdvanced,
				Sources:  env("QUEUE_READY_HUB_MAX_ENTRIES_PER_SCOPE"),
				Usage:    "Maximum ready+deferred entries per L4 scope in each mounted queue shard ReadyHub (0 defaults to 2500).",
			},
			&cli.IntFlag{
				Name:     "claim-work-limit",
				Category: catAdvanced,
				Value:    0,
				Sources:  env("CLAIM_WORK_LIMIT"),
				Usage:    "Node-wide limit on concurrent ClaimWork long-poll RPCs (0 defaults to 2048).",
			},
			&cli.BoolFlag{
				Name:     "disable-lz4-wal",
				Category: catAdvanced,
				Sources:  env("DISABLE_LZ4_WAL"),
				Usage:    "Disable LZ4 compression on all WAL stripes.",
			},
			&cli.IntFlag{
				Name:     "wal-stripes",
				Category: catAdvanced,
				Value:    1,
				Sources:  env("WAL_STRIPES"),
				Usage:    fmt.Sprintf("Number of WAL stripes in a new WAL directory (1–%d).  Keep the same count on restart.", cluster.MaxWALStripes),
			},
			&cli.DurationFlag{
				Name:     "wal-delay",
				Category: catAdvanced,
				Value:    clusterfx.DefaultServerWALDelay,
				Sources:  env("WAL_DELAY"),
				Usage:    "WAL group-commit linger delay (0 = immediate per-batch Fdatasync).",
			},
			&cli.IntFlag{
				Name:     "max-concurrent-catchups",
				Category: catAdvanced,
				Value:    cluster.DefaultMaxConcurrentCatchups,
				Sources:  env("MAX_CONCURRENT_CATCHUPS"),
				Usage:    "Maximum concurrent catchups per pool on this node. Run shards use one pool. Idem, KV and queue shards share the other.",
			},
			&cli.Int64Flag{
				Name:     "catchup-bandwidth-bytes-per-sec",
				Category: catAdvanced,
				Sources:  env("CATCHUP_BANDWIDTH_BYTES_PER_SEC"),
				Usage:    "Shared snapshot download limit on this node in bytes/sec. Zero defaults to 256 MiB/s. Negative disables the limit.",
			},
			&cli.Int64Flag{
				Name:     "catchup-flush-bytes-per-sec",
				Category: catAdvanced,
				Sources:  env("CATCHUP_FLUSH_BYTES_PER_SEC"),
				Usage:    "Limit per run snapshot flush on the primary in bytes/sec. Zero defaults to 128 MiB/s. Negative disables the limit.",
			},
			&cli.IntFlag{
				Name:     "mount-concurrency",
				Category: catAdvanced,
				Sources:  env("MOUNT_CONCURRENCY"),
				Usage:    "Maximum number of shards mounted concurrently during table reconciliation (0 uses default).",
			},
			&cli.IntFlag{
				Name:     "repl-max-in-flight",
				Category: catAdvanced,
				Value:    cluster.DefaultNodeReplMaxInFlightBatches,
				Sources:  env("REPL_MAX_IN_FLIGHT"),
				Usage:    "Maximum concurrent in-flight Control-lane replication batches per (shard, peer).",
			},
			&cli.IntFlag{
				Name:     "repl-max-in-flight-bulk",
				Category: catAdvanced,
				Value:    cluster.DefaultNodeReplMaxInFlightBulkBatches,
				Sources:  env("REPL_MAX_IN_FLIGHT_BULK"),
				Usage:    "Maximum concurrent in-flight Bulk-lane replication batches per (shard, peer).",
			},
			&cli.IntFlag{
				Name:     "repl-max-in-flight-bytes",
				Category: catAdvanced,
				Sources:  env("REPL_MAX_IN_FLIGHT_BYTES"),
				Usage:    "Maximum in-flight replication bytes per (shard, peer) (0 auto-scales from host/cgroup RAM).",
			},
			&cli.IntFlag{
				Name:     "repl-max-bulk-batch-bytes",
				Category: catAdvanced,
				Value:    cluster.DefaultReplMaxBulkBatchBytes,
				Sources:  env("REPL_MAX_BULK_BATCH_BYTES"),
				Usage:    "Maximum encoded bulk replication batch size in bytes when coalescing large records.",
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

	acceptedAuthTokens, err := readAcceptedAuthTokens(cmd)
	if err != nil {
		return clusterfx.Config{}, err
	}

	debugAuthToken, err := readDebugAuthToken(cmd)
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
		NodeID:              nodeID,
		AZ:                  cmd.String("az"),
		ShardKinds:          shardKinds,
		BindAddr:            cmd.String("bind-addr"),
		AdvertiseAddr:       cmd.String("advertise-addr"),
		RaftAddr:            cmd.String("raft-addr"),
		RaftAdvertiseAddr:   cmd.String("raft-advertise-addr"),
		HTTPAddr:            cmd.String("http-addr"),
		DataDir:             cmd.String("data-dir"),
		WALDir:              cmd.String("wal-dir"),
		Seeds:               cmd.StringSlice("seeds"),
		Join:                cmd.StringSlice("join"),
		Peers:               peers,
		NoBootstrap:         cmd.Bool("no-bootstrap"),
		BootstrapExpect:     cmd.Int("bootstrap-expect"),
		ReplicationFactor:   cmd.Int("rf"),
		ShardCount:          shardCount,
		IdemShardCount:      idemShardCount,
		KVShardCount:        cmd.Int("kv-shards"),
		QueueShardCount:     cmd.Int("queue-shards"),
		QueuePartitionCount: cmd.Int("queue-partitions"),
		KeyTTL:              cmd.Duration("key-ttl"),
		Security: clusterfx.SecurityConfig{
			AuthToken:          authToken,
			AcceptedAuthTokens: acceptedAuthTokens,
			DebugAuthToken:     debugAuthToken,
			ServerTLS:          tlsCfg.server,
			ClientTLS:          tlsCfg.client,
			RaftServerTLS:      tlsCfg.raftServer,
			RaftClientTLS:      tlsCfg.raftClient,
			LoopbackOnly:       cmd.Bool("loopback-only"),
		},
		Observability: clusterfx.ObservabilityConfig{
			DisableDebugHTTP: cmd.Bool("disable-debug-http"),
			Pprof:            cmd.Bool("pprof"),
			Metrics:          cmd.String("metrics"),
			MetricsInterval:  cmd.Duration("metrics-interval"),
		},
		Admission: clusterfx.AdmissionConfig{
			WALMaxPendingBytes:        cmd.Int64("wal-max-pending-bytes"),
			DisableDiskAdmission:      cmd.Bool("disable-disk-admission"),
			MinFreeDiskBytes:          cmd.Uint64("min-free-disk-bytes"),
			DiskRejectUsedPct:         cmd.Int("disk-reject-used-pct"),
			DiskRecoverUsedPct:        cmd.Int("disk-recover-used-pct"),
			DiskProbeInterval:         cmd.Duration("disk-probe-interval"),
			DisableDynamicGoMemLimit:  cmd.Bool("disable-dynamic-gomemlimit"),
			NodeMemoryTotalBytes:      cmd.Int64("node-memory-total-bytes"),
			NodeRunArenaBudgetBytes:   cmd.Int64("node-run-arena-budget-bytes"),
			NodeQueueArenaBudgetBytes: cmd.Int64("node-queue-arena-budget-bytes"),
			NodeTailBudgetBytes:       cmd.Int64("node-tail-budget-bytes"),
			NodeStagingBudgetBytes:    cmd.Int64("node-staging-budget-bytes"),
		},
		Tuning: clusterfx.TuningConfig{
			RunMaxRuns:                      cmd.Int("run-max-runs"),
			RunIndexSprigs:                  cmd.Int("run-index-sprigs"),
			RunArenaBytes:                   cmd.Int("run-arena-bytes"),
			RunFlushAge:                     cmd.Duration("run-flush-age"),
			RunHighWaterMark:                cmd.Float64("run-high-watermark"),
			RunMaintInterval:                cmd.Duration("run-maint-interval"),
			RunIndexBudgetBytes:             cmd.Int64("run-index-budget-bytes"),
			PebbleMaxConcurrentCompactions:  cmd.Int("pebble-max-concurrent-compactions"),
			PebbleTargetByteDeletionRate:    cmd.Int("pebble-target-byte-deletion-rate"),
			IdemPebbleCacheBytes:            cmd.Int64("idem-pebble-cache-bytes"),
			KVPebblePoolDBs:                 cmd.Int("kv-pebble-pool-dbs"),
			KVCacheBytes:                    cmd.Int64("kv-cache-bytes"),
			KVMemTableBytes:                 cmd.Int("kv-memtable-bytes"),
			QueueV2:                         cmd.Bool("queue-v2"),
			QueuePebblePoolDBs:              cmd.Int("queue-pebble-pool-dbs"),
			QueueDirectColdLeadMS:           cmd.Int64("queue-direct-cold-lead-ms"),
			QueueMaxSegmentsPerSST:          cmd.Int("queue-max-segments-per-sst"),
			QueueMaxSSTDueSpanMS:            cmd.Int64("queue-max-sst-due-span-ms"),
			QueueColdLogSegmentBytes:        cmd.Int64("queue-coldlog-segment-bytes"),
			QueueColdLogSealIdleAge:         cmd.Duration("queue-coldlog-seal-idle-age"),
			QueueReadPoolMaxBytes:           cmd.Int64("queue-read-pool-max-bytes"),
			QueueReadPoolMaxTenantBytes:     cmd.Int64("queue-read-pool-max-tenant-bytes"),
			QueueColdIndexMemTableBytes:     cmd.Int("queue-cold-index-memtable-bytes"),
			QueueArenaMaxBytes:              cmd.Int64("queue-arena-max-bytes"),
			QueueReadyHubMaxEntries:         cmd.Int("queue-ready-hub-max-entries"),
			QueueReadyHubMaxEntriesPerScope: cmd.Int("queue-ready-hub-max-entries-per-scope"),
			ClaimWorkLimit:                  cmd.Int("claim-work-limit"),
			ReportInterval:                  cmd.Duration("report-interval"),
			AckTimeout:                      cmd.Duration("ack-timeout"),
			DrainTimeout:                    cmd.Duration("drain-timeout"),
			LeaseTTL:                        cmd.Duration("lease-ttl"),
			MaxDrift:                        cmd.Duration("max-drift"),
			WALStripes:                      cmd.Int("wal-stripes"),
			WALDelay:                        cmd.Duration("wal-delay"),
			DisableLZ4WAL:                   cmd.Bool("disable-lz4-wal"),
			MaxConcurrentCatchups:           cmd.Int("max-concurrent-catchups"),
			CatchupBandwidthBytesPerSec:     cmd.Int64("catchup-bandwidth-bytes-per-sec"),
			CatchupFlushBytesPerSec:         cmd.Int64("catchup-flush-bytes-per-sec"),
			MountConcurrency:                cmd.Int("mount-concurrency"),
			ReplMaxInFlightBatches:          cmd.Int("repl-max-in-flight"),
			ReplMaxInFlightBulkBatches:      cmd.Int("repl-max-in-flight-bulk"),
			ReplMaxInFlightBytes:            cmd.Int("repl-max-in-flight-bytes"),
			ReplMaxBulkBatchBytes:           cmd.Int("repl-max-bulk-batch-bytes"),
			DiscoveryInterval:               cmd.Duration("discovery-interval"),
			DiscoveryTimeout:                cmd.Duration("discovery-timeout"),
			VoterReplaceAfter:               cmd.Duration("voter-replace-after"),
			DisableAutoVoterReplace:         cmd.Bool("disable-auto-voter-replace"),
			SkipDrain:                       cmd.Bool("skip-drain"),
		},
		Logger: logr,
	}
	if cfg.Tuning.WALStripes < 1 {
		return clusterfx.Config{}, cli.Exit("--wal-stripes must be at least 1", 2)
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

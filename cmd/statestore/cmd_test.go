package statestore

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/consts"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/clusterfx"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

func parseNodeConfig(t *testing.T, args ...string) (clusterfx.Config, int, error) {
	t.Helper()
	root := Command()
	root.ExitErrHandler = func(context.Context, *cli.Command, error) {}

	var cfg clusterfx.Config
	for _, c := range root.Commands {
		if c.Name == "node" {
			c.Action = func(ctx context.Context, cmd *cli.Command) error {
				var err error
				cfg, err = nodeConfig(ctx, cmd)
				return err
			}
		}
	}

	err := root.Run(context.Background(), append([]string{"statestore"}, args...))
	if exit, ok := err.(cli.ExitCoder); ok {
		return cfg, exit.ExitCode(), err
	}
	return cfg, 0, err
}

func TestCommandFlagsAndDefaults(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	dataDir := t.TempDir()

	cfg, code, err := parseNodeConfig(t,
		"node",
		"--bind-addr", "127.0.0.1:9001",
		"--raft-addr", "127.0.0.1:9002",
		"--data-dir", dataDir,
	)
	require.NoError(t, err)
	require.Zero(t, code)
	require.NotEmpty(t, cfg.NodeID)
	require.Equal(t, "127.0.0.1:9001", cfg.BindAddr)
	require.Equal(t, "127.0.0.1:9002", cfg.RaftAddr)
	require.Equal(t, ":8080", cfg.HTTPAddr)
	require.Equal(t, dataDir, cfg.DataDir)
	require.Equal(t, 16, cfg.ShardCount)
	require.Equal(t, 4, cfg.IdemShardCount)
	require.Equal(t, cluster.DefaultKVCacheBytes, cfg.KVCacheBytes)
	require.Equal(t, cluster.DefaultKVMemTableBytes, cfg.KVMemTableBytes)
	require.Equal(t, cluster.DefaultQueueColdIndexMemTableBytes, cfg.QueueColdIndexMemTableBytes)
	require.Equal(t, cluster.DefaultIdemPebbleCacheBytes, cfg.IdemPebbleCacheBytes)
	require.Equal(t, cluster.DefaultMaxConcurrentCatchups, cfg.MaxConcurrentCatchups)
	require.Zero(t, cfg.MountConcurrency)
	require.Zero(t, cfg.RunMaxRuns)
	require.Zero(t, cfg.RunIndexBudgetBytes)
	require.Equal(t, consts.FunctionIdempotencyPeriod, cfg.KeyTTL)
	require.Equal(t, consts.FunctionIdempotencyPeriod, cfg.ClaimTTL)
	require.Equal(t, 30*time.Second, cfg.DrainTimeout)
	require.Equal(t, clusterfx.MetricsPrometheus, cfg.Metrics)
	require.False(t, cfg.Pprof)
	require.False(t, cfg.SkipDrain)
}

func TestCommandFullFlagsAndPeers(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	dataDir := t.TempDir()
	walDir := t.TempDir()

	cfg, code, err := parseNodeConfig(t,
		"--seeds", "10.0.0.1:9001",
		"--seeds", "10.0.0.2:9001",
		"node",
		"--node-id", "ss-1",
		"--az", "us-east-1a",
		"--bind-addr", "0.0.0.0:9001",
		"--advertise-addr", "10.0.0.1:9001",
		"--raft-addr", "10.0.0.1:9002",
		"--http-addr", "127.0.0.1:8081",
		"--data-dir", dataDir,
		"--wal-dir", walDir,
		"--peers", "ss-1=10.0.0.1:9002@10.0.0.1:9001@us-east-1a",
		"--peers", "ss-2=10.0.0.2:9002@10.0.0.2:9001@us-east-1b",
		"--peers", "ss-3=10.0.0.3:9002@10.0.0.3:9001@us-east-1c",
		"--bootstrap-expect", "3",
		"--shards", "64",
		"--idem-shards", "8",
		"--idem-pebble-cache-bytes", "201326592",
		"--rf", "3",
		"--key-ttl", "48h",
		"--claim-ttl", "12h",
		"--run-max-runs", "262144",
		"--run-index-sprigs", "64",
		"--run-arena-bytes", "33554432",
		"--run-flush-age", "45s",
		"--run-high-watermark", "0.75",
		"--run-maint-interval", "2s",
		"--run-index-budget-bytes", "4294967296",
		"--report-interval", "250ms",
		"--ack-timeout", "400ms",
		"--drain-timeout", "15s",
		"--lease-ttl", "2s",
		"--max-drift", "200ms",
		"--metrics", "none",
		"--pprof",
		"--skip-drain",
		"--disable-lz4-wal",
		"--max-concurrent-catchups", "6",
		"--mount-concurrency", "3",
	)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, "ss-1", cfg.NodeID)
	require.Equal(t, "us-east-1a", cfg.AZ)
	require.Equal(t, "0.0.0.0:9001", cfg.BindAddr)
	require.Equal(t, "10.0.0.1:9001", cfg.AdvertiseAddr)
	require.Equal(t, "10.0.0.1:9002", cfg.RaftAddr)
	require.Equal(t, "127.0.0.1:8081", cfg.HTTPAddr)
	require.Equal(t, dataDir, cfg.DataDir)
	require.Equal(t, walDir, cfg.WALDir)
	require.Equal(t, []string{"10.0.0.1:9001", "10.0.0.2:9001"}, cfg.Seeds)
	require.Len(t, cfg.Peers, 3)
	require.Equal(t, clusterfx.PeerConfig{
		ID:       "ss-2",
		RaftAddr: "10.0.0.2:9002",
		Addr:     "10.0.0.2:9001",
		AZ:       "us-east-1b",
		Voter:    true,
	}, cfg.Peers[1])
	require.Equal(t, 3, cfg.BootstrapExpect)
	require.Equal(t, 64, cfg.ShardCount)
	require.Equal(t, 8, cfg.IdemShardCount)
	require.Equal(t, int64(201326592), cfg.IdemPebbleCacheBytes)
	require.Equal(t, 3, cfg.ReplicationFactor)
	require.Equal(t, 48*time.Hour, cfg.KeyTTL)
	require.Equal(t, 12*time.Hour, cfg.ClaimTTL)
	require.Equal(t, 262144, cfg.RunMaxRuns)
	require.Equal(t, 64, cfg.RunIndexSprigs)
	require.Equal(t, 33554432, cfg.RunArenaBytes)
	require.Equal(t, 45*time.Second, cfg.RunFlushAge)
	require.Equal(t, 0.75, cfg.RunHighWaterMark)
	require.Equal(t, 2*time.Second, cfg.RunMaintInterval)
	require.Equal(t, int64(4294967296), cfg.RunIndexBudgetBytes)
	require.Equal(t, 250*time.Millisecond, cfg.ReportInterval)
	require.Equal(t, 400*time.Millisecond, cfg.AckTimeout)
	require.Equal(t, 15*time.Second, cfg.DrainTimeout)
	require.Equal(t, 2*time.Second, cfg.LeaseTTL)
	require.Equal(t, 200*time.Millisecond, cfg.MaxDrift)
	require.Equal(t, clusterfx.MetricsNone, cfg.Metrics)
	require.True(t, cfg.Pprof)
	require.True(t, cfg.SkipDrain)
	require.True(t, cfg.DisableLZ4WAL)
	require.Equal(t, 6, cfg.MaxConcurrentCatchups)
	require.Equal(t, 3, cfg.MountConcurrency)
}

func TestCommandShardKinds(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	dataDir := t.TempDir()
	base := func(extra ...string) []string {
		return append([]string{
			"node",
			"--node-id", "n1",
			"--bind-addr", "127.0.0.1:9001",
			"--raft-addr", "127.0.0.1:9002",
			"--data-dir", dataDir,
		}, extra...)
	}

	cfg, code, err := parseNodeConfig(t, base()...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, cluster.ShardKindSet(0), cfg.ShardKinds, "no flag accepts every kind")

	cfg, code, err = parseNodeConfig(t, base("--shard-kinds", "run")...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, cluster.NewShardKindSet(cluster.ShardKindRun), cfg.ShardKinds)
	require.Equal(t, 16, cfg.ShardCount)
	require.Equal(t, 4, cfg.IdemShardCount)
	require.Equal(t, cluster.DefaultIdemPebbleCacheBytes, cfg.IdemPebbleCacheBytes)
	require.Equal(t, cluster.DefaultMaxConcurrentCatchups, cfg.MaxConcurrentCatchups)
	require.Zero(t, cfg.MountConcurrency)
	require.Zero(t, cfg.RunMaxRuns)
	require.Zero(t, cfg.RunIndexBudgetBytes)

	cfg, code, err = parseNodeConfig(t, base("--shard-kinds", "idem")...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, cluster.NewShardKindSet(cluster.ShardKindIdem), cfg.ShardKinds)
	require.Equal(t, 0, cfg.ShardCount)
	require.Equal(t, 4, cfg.IdemShardCount)

	cfg, code, err = parseNodeConfig(t, base("--shard-kinds=run,idem,kv")...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, cluster.NewShardKindSet(cluster.ShardKindRun, cluster.ShardKindIdem, cluster.ShardKindKV), cfg.ShardKinds)
	require.Equal(t, 16, cfg.ShardCount)
	require.Equal(t, 4, cfg.IdemShardCount)
	require.Equal(t, cluster.DefaultIdemPebbleCacheBytes, cfg.IdemPebbleCacheBytes)
	require.Equal(t, cluster.DefaultMaxConcurrentCatchups, cfg.MaxConcurrentCatchups)
	require.Zero(t, cfg.MountConcurrency)
	require.Zero(t, cfg.RunMaxRuns)
	require.Zero(t, cfg.RunIndexBudgetBytes)

	// Bootstrapping with --shard-kinds kv and no --kv-shards produces 0 shards and must fail.
	_, code, err = parseNodeConfig(t, base("--shard-kinds", "kv")...)
	require.Error(t, err)
	require.Equal(t, 2, code)
	require.ErrorContains(t, err, "at least one shard")

	// With --no-bootstrap, a kv-only joiner node may have 0 local bootstrap shards.
	cfg, code, err = parseNodeConfig(t, base("--shard-kinds", "kv", "--no-bootstrap")...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, cluster.NewShardKindSet(cluster.ShardKindKV), cfg.ShardKinds)
	require.Equal(t, 0, cfg.ShardCount)
	require.Equal(t, 0, cfg.IdemShardCount)
	require.Equal(t, 0, cfg.KVShardCount)

	cfg, code, err = parseNodeConfig(t, base("--shard-kinds", "kv", "--kv-shards", "6")...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, cluster.NewShardKindSet(cluster.ShardKindKV), cfg.ShardKinds)
	require.Equal(t, 0, cfg.ShardCount)
	require.Equal(t, 0, cfg.IdemShardCount)
	require.Equal(t, 6, cfg.KVShardCount)
	require.Equal(t, cluster.DefaultKVCacheBytes, cfg.KVCacheBytes)
	require.Equal(t, cluster.DefaultKVMemTableBytes, cfg.KVMemTableBytes)

	cfg, code, err = parseNodeConfig(t, base(
		"--shard-kinds", "kv",
		"--shards", "0",
		"--idem-shards", "0",
		"--kv-shards", "18",
		"--rf", "3",
		"--bootstrap-expect", "3",
		"--join", "127.0.0.1:9001",
	)...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, cluster.NewShardKindSet(cluster.ShardKindKV), cfg.ShardKinds)
	require.Equal(t, 0, cfg.ShardCount)
	require.Equal(t, 0, cfg.IdemShardCount)
	require.Equal(t, 18, cfg.KVShardCount)
	require.Equal(t, 3, cfg.ReplicationFactor)
	require.Equal(t, 3, cfg.BootstrapExpect)

	_, code, err = parseNodeConfig(t, base(
		"--shard-kinds", "kv",
		"--kv-shards", "6",
		"--rf", "3",
		"--bootstrap-expect", "2",
	)...)
	require.Error(t, err)
	require.Equal(t, 2, code)
	require.ErrorContains(t, err, "BootstrapExpect")

	// Explicit --shards / --idem-shards flags or env overrides still take effect
	// on restricted nodes (e.g. mixed-pool voters).
	cfg, code, err = parseNodeConfig(t, base(
		"--shard-kinds", "kv",
		"--shards", "12",
		"--idem-shards", "2",
		"--kv-shards", "6",
	)...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, 12, cfg.ShardCount)
	require.Equal(t, 2, cfg.IdemShardCount)
	require.Equal(t, 6, cfg.KVShardCount)

	// Explicitly enabling Run shards with zero Idem shards must fail validation.
	_, code, err = parseNodeConfig(t, base("--shards", "8", "--idem-shards", "0")...)
	require.Error(t, err)
	require.Equal(t, 2, code)
	require.ErrorContains(t, err, "IdemShardCount")

	t.Setenv(envPrefix+"SHARDS", "8")
	t.Setenv(envPrefix+"IDEM_SHARDS", "2")
	cfg, code, err = parseNodeConfig(t, base("--shard-kinds", "kv", "--kv-shards", "6")...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, 8, cfg.ShardCount)
	require.Equal(t, 2, cfg.IdemShardCount)
	require.Equal(t, 6, cfg.KVShardCount)
	t.Setenv(envPrefix+"SHARDS", "")
	t.Setenv(envPrefix+"IDEM_SHARDS", "")

	cfg, code, err = parseNodeConfig(t, base(
		"--shard-kinds", "kv",
		"--kv-shards", "24",
		"--kv-cache-bytes", fmt.Sprintf("%d", int64(2<<30)),
		"--kv-memtable-bytes", fmt.Sprintf("%d", 20<<20),
	)...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, 24, cfg.KVShardCount)
	require.Equal(t, int64(2<<30), cfg.KVCacheBytes)
	require.Equal(t, 20<<20, cfg.KVMemTableBytes)

	_, code, err = parseNodeConfig(t, base("--kv-shards", "1", "--kv-cache-bytes", fmt.Sprintf("%d", int64(128<<20)))...)
	require.Error(t, err)
	require.Equal(t, 2, code)
	require.ErrorContains(t, err, "kv cache")

	cfg, code, err = parseNodeConfig(t, base("--kv-shards", "1")...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, 1, cfg.KVShardCount)

	cfg, code, err = parseNodeConfig(t, base("--shard-kinds", "idem", "--shard-kinds", " run ")...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, cluster.NewShardKindSet(cluster.ShardKindRun, cluster.ShardKindIdem), cfg.ShardKinds)

	t.Setenv(envPrefix+"SHARD_KINDS", "kv")
	cfg, code, err = parseNodeConfig(t, base("--no-bootstrap")...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, cluster.NewShardKindSet(cluster.ShardKindKV), cfg.ShardKinds)
	t.Setenv(envPrefix+"SHARD_KINDS", "")

	_, code, err = parseNodeConfig(t, base("--shard-kinds", "run,loops")...)
	require.Error(t, err)
	require.Equal(t, 2, code)
	require.ErrorContains(t, err, `unknown shard kind "loops"`)
}

func TestCommandQueueFlags(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	dataDir := t.TempDir()
	base := func(extra ...string) []string {
		return append([]string{
			"node",
			"--node-id", "n1",
			"--bind-addr", "127.0.0.1:9001",
			"--raft-addr", "127.0.0.1:9002",
			"--data-dir", dataDir,
		}, extra...)
	}

	cfg, code, err := parseNodeConfig(t, base(
		"--shard-kinds", "queue",
		"--queue-shards", "4",
		"--queue-cold-index-memtable-bytes", fmt.Sprintf("%d", 8<<20),
		"--claim-work-limit", "256",
	)...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, cluster.NewShardKindSet(cluster.ShardKindQueue), cfg.ShardKinds)
	require.Equal(t, 0, cfg.ShardCount)
	require.Equal(t, 0, cfg.IdemShardCount)
	require.Equal(t, 4, cfg.QueueShardCount)
	require.Equal(t, 8<<20, cfg.QueueColdIndexMemTableBytes)
	require.Equal(t, 256, cfg.ClaimWorkLimit)

	cfg, code, err = parseNodeConfig(t, base("--shard-kinds=run,idem,kv,queue")...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, cluster.NewShardKindSet(cluster.ShardKindRun, cluster.ShardKindIdem, cluster.ShardKindKV, cluster.ShardKindQueue), cfg.ShardKinds)
	require.Equal(t, cluster.DefaultQueueColdIndexMemTableBytes, cfg.QueueColdIndexMemTableBytes)

	// Bootstrapping --shard-kinds queue without --queue-shards must fail fast.
	_, code, err = parseNodeConfig(t, base("--shard-kinds", "queue")...)
	require.Error(t, err)
	require.Equal(t, 2, code)
	require.ErrorContains(t, err, "at least one shard")

	// Non-bootstrap queue-only node without --queue-shards is valid.
	cfg, code, err = parseNodeConfig(t, base("--shard-kinds", "queue", "--no-bootstrap")...)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, 0, cfg.QueueShardCount)
	require.Equal(t, cluster.DefaultQueueColdIndexMemTableBytes, cfg.QueueColdIndexMemTableBytes)

	// Heterogeneous --shard-kinds queue budget check catches undersized --kv-cache-bytes.
	_, code, err = parseNodeConfig(t, base(
		"--shard-kinds", "queue",
		"--join", "127.0.0.1:9001",
		"--bootstrap-expect", "10",
		"--queue-shards", "48",
		"--kv-cache-bytes", fmt.Sprintf("%d", int64(512<<20)),
	)...)
	require.Error(t, err)
	require.Equal(t, 2, code)
	require.ErrorContains(t, err, "shared pebble kv cache")

	// Verify --kv-cache-bytes flag help documents the shared KV + Queue formula.
	var kvCacheUsage string
	for _, f := range nodeCommand().Flags {
		if f.Names()[0] == "kv-cache-bytes" {
			kvCacheUsage = f.(*cli.Int64Flag).Usage
			break
		}
	}
	require.Contains(t, kvCacheUsage, "kv-memtable-bytes")
	require.Contains(t, kvCacheUsage, "queue-cold-index-memtable-bytes")
	require.Contains(t, kvCacheUsage, "256 MiB")

	t.Run("env overrides", func(t *testing.T) {
		t.Setenv(envPrefix+"QUEUE_SHARDS", "3")
		t.Setenv(envPrefix+"QUEUE_COLD_INDEX_MEMTABLE_BYTES", fmt.Sprintf("%d", 4<<20))
		t.Setenv(envPrefix+"CLAIM_WORK_LIMIT", "128")
		cfg, code, err := parseNodeConfig(t, base("--shard-kinds", "queue")...)
		require.NoError(t, err)
		require.Zero(t, code)
		require.Equal(t, 3, cfg.QueueShardCount)
		require.Equal(t, 4<<20, cfg.QueueColdIndexMemTableBytes)
		require.Equal(t, 128, cfg.ClaimWorkLimit)
	})
}

func TestCommandNonVoterWithSeeds(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	dataDir := t.TempDir()

	cfg, code, err := parseNodeConfig(t,
		"--seeds", "10.0.0.1:9001",
		"node",
		"--node-id", "storage-4",
		"--bind-addr", "127.0.0.1:9004",
		"--data-dir", dataDir,
		"--shards", "0",
	)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Empty(t, cfg.RaftAddr)
	require.Equal(t, []string{"10.0.0.1:9001"}, cfg.Seeds)
}

func TestCommandValidationRejectsInvalidFlags(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	dataDir := t.TempDir()

	base := func(extra ...string) []string {
		return append([]string{
			"node",
			"--node-id", "n1",
			"--bind-addr", "127.0.0.1:9001",
			"--raft-addr", "127.0.0.1:9002",
			"--data-dir", dataDir,
		}, extra...)
	}

	t.Run("missing both raft-addr and seeds", func(t *testing.T) {
		_, code, _ := parseNodeConfig(t,
			"node",
			"--node-id", "n1",
			"--bind-addr", "127.0.0.1:9001",
			"--data-dir", dataDir,
		)
		require.Equal(t, 2, code)
	})

	t.Run("zero key-ttl", func(t *testing.T) {
		_, code, _ := parseNodeConfig(t, base("--key-ttl", "0s")...)
		require.Equal(t, 2, code)
	})

	t.Run("zero claim-ttl is accepted as deprecated no-op", func(t *testing.T) {
		cfg, code, err := parseNodeConfig(t, base("--claim-ttl", "0s")...)
		require.NoError(t, err)
		require.Zero(t, code)
		require.Zero(t, cfg.ClaimTTL)
	})

	t.Run("invalid run high-watermark", func(t *testing.T) {
		_, code, _ := parseNodeConfig(t, base("--run-high-watermark", "1.5")...)
		require.Equal(t, 2, code)
	})

	t.Run("run index budget too small", func(t *testing.T) {
		_, code, _ := parseNodeConfig(t, base("--run-index-budget-bytes", "1024")...)
		require.Equal(t, 2, code)
	})

	t.Run("invalid rf", func(t *testing.T) {
		_, code, _ := parseNodeConfig(t, base("--rf", "4")...)
		require.Equal(t, 2, code)
	})

	t.Run("invalid metrics", func(t *testing.T) {
		_, code, _ := parseNodeConfig(t, base("--metrics", "statsd")...)
		require.Equal(t, 2, code)
	})

	t.Run("malformed peers", func(t *testing.T) {
		_, code, _ := parseNodeConfig(t, base("--peers", "missing-equals")...)
		require.Equal(t, 2, code)

		_, code, _ = parseNodeConfig(t, base("--peers", "n1=127.0.0.1:9002", "--peers", "n1=127.0.0.1:9003")...)
		require.Equal(t, 2, code)

		_, code, _ = parseNodeConfig(t, base("--peers", "n1=a@b@c@d")...)
		require.Equal(t, 2, code)
	})

	t.Run("loopback-only rejects non-loopback bind addr", func(t *testing.T) {
		_, code, _ := parseNodeConfig(t,
			"node",
			"--node-id", "n1",
			"--bind-addr", "0.0.0.0:9001",
			"--raft-addr", "127.0.0.1:9002",
			"--http-addr", "127.0.0.1:8080",
			"--data-dir", dataDir,
			"--loopback-only",
		)
		require.Equal(t, 2, code)
	})

	t.Run("join requires raft-addr", func(t *testing.T) {
		_, code, _ := parseNodeConfig(t,
			"--seeds", "127.0.0.1:9001",
			"node",
			"--node-id", "n1",
			"--bind-addr", "127.0.0.1:9001",
			"--data-dir", dataDir,
			"--join", "127.0.0.1:9001",
		)
		require.Equal(t, 2, code)
	})

	t.Run("kv-memtable-bytes range validation", func(t *testing.T) {
		for _, bad := range []int{1024, 512 << 10, 4 << 30, 8 << 30} {
			_, code, err := parseNodeConfig(t, base("--kv-memtable-bytes", fmt.Sprintf("%d", bad))...)
			require.Error(t, err, "expected error for --kv-memtable-bytes=%d", bad)
			require.Equal(t, 2, code)
			require.ErrorContains(t, err, "KVMemTableBytes")
		}
		for _, good := range []int{0, 1 << 20, 20 << 20, 64 << 20} {
			cfg, code, err := parseNodeConfig(t, base("--kv-memtable-bytes", fmt.Sprintf("%d", good))...)
			require.NoError(t, err, "expected valid --kv-memtable-bytes=%d", good)
			require.Zero(t, code)
			require.Equal(t, good, cfg.KVMemTableBytes)
		}
	})

	t.Run("queue flags validation", func(t *testing.T) {
		_, code, err := parseNodeConfig(t, base("--queue-shards", "-1")...)
		require.Error(t, err)
		require.Equal(t, 2, code)
		require.ErrorContains(t, err, "QueueShardCount")

		_, code, err = parseNodeConfig(t, base("--claim-work-limit", "-1")...)
		require.Error(t, err)
		require.Equal(t, 2, code)
		require.ErrorContains(t, err, "ClaimWorkLimit")

		for _, bad := range []int{1024, 512 << 10, 4 << 30} {
			_, code, err := parseNodeConfig(t, base("--queue-cold-index-memtable-bytes", fmt.Sprintf("%d", bad))...)
			require.Error(t, err, "expected error for --queue-cold-index-memtable-bytes=%d", bad)
			require.Equal(t, 2, code)
			require.ErrorContains(t, err, "QueueColdIndexMemTableBytes")
		}
	})
}

func TestCommandJoinAndLoopbackFlags(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	dataDir := t.TempDir()

	cfg, code, err := parseNodeConfig(t,
		"node",
		"--node-id", "ss-disc-1",
		"--bind-addr", "127.0.0.1:9001",
		"--raft-addr", "127.0.0.1:9002",
		"--http-addr", "127.0.0.1:8080",
		"--data-dir", dataDir,
		"--join", "_statestore._tcp.cluster.local",
		"--join", "127.0.0.1:9003",
		"--bootstrap-expect", "3",
		"--discovery-interval", "100ms",
		"--discovery-timeout", "1500ms",
		"--metrics", "otlp",
		"--metrics-interval", "500ms",
		"--loopback-only",
	)
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, []string{"_statestore._tcp.cluster.local", "127.0.0.1:9003"}, cfg.Join)
	require.Equal(t, 3, cfg.BootstrapExpect)
	require.Equal(t, 100*time.Millisecond, cfg.DiscoveryInterval)
	require.Equal(t, 1500*time.Millisecond, cfg.DiscoveryTimeout)
	require.Equal(t, clusterfx.MetricsOTLP, cfg.Metrics)
	require.Equal(t, 500*time.Millisecond, cfg.MetricsInterval)
	require.True(t, cfg.LoopbackOnly)
}

func TestCommandEnvOverrides(t *testing.T) {
	t.Setenv(authTokenEnv, "")
	dataDir := t.TempDir()
	t.Setenv(envPrefix+"NODE_ID", "env-node-1")
	t.Setenv(envPrefix+"BIND_ADDR", "127.0.0.1:9101")
	t.Setenv(envPrefix+"RAFT_ADDR", "127.0.0.1:9102")
	t.Setenv(envPrefix+"DATA_DIR", dataDir)
	t.Setenv(envPrefix+"KEY_TTL", "6h")
	t.Setenv(envPrefix+"CLAIM_TTL", "3h")
	t.Setenv(envPrefix+"RUN_MAX_RUNS", "4096")
	t.Setenv(envPrefix+"RUN_INDEX_SPRIGS", "16")
	t.Setenv(envPrefix+"RUN_ARENA_BYTES", "16777216")
	t.Setenv(envPrefix+"RUN_FLUSH_AGE", "20s")
	t.Setenv(envPrefix+"RUN_HIGH_WATERMARK", "0.8")
	t.Setenv(envPrefix+"RUN_MAINT_INTERVAL", "-1s")
	t.Setenv(envPrefix+"RUN_INDEX_BUDGET_BYTES", "536870912")
	t.Setenv(envPrefix+"IDEM_PEBBLE_CACHE_BYTES", "100663296")
	t.Setenv(envPrefix+"MAX_CONCURRENT_CATCHUPS", "8")
	t.Setenv(envPrefix+"MOUNT_CONCURRENCY", "5")

	cfg, code, err := parseNodeConfig(t, "node")
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, "env-node-1", cfg.NodeID)
	require.Equal(t, "127.0.0.1:9101", cfg.BindAddr)
	require.Equal(t, "127.0.0.1:9102", cfg.RaftAddr)
	require.Equal(t, 6*time.Hour, cfg.KeyTTL)
	require.Equal(t, 3*time.Hour, cfg.ClaimTTL)
	require.Equal(t, 4096, cfg.RunMaxRuns)
	require.Equal(t, 16, cfg.RunIndexSprigs)
	require.Equal(t, 16777216, cfg.RunArenaBytes)
	require.Equal(t, 20*time.Second, cfg.RunFlushAge)
	require.Equal(t, 0.8, cfg.RunHighWaterMark)
	require.Equal(t, -time.Second, cfg.RunMaintInterval)
	require.Equal(t, int64(536870912), cfg.RunIndexBudgetBytes)
	require.Equal(t, int64(100663296), cfg.IdemPebbleCacheBytes)
	require.Equal(t, 8, cfg.MaxConcurrentCatchups)
	require.Equal(t, 5, cfg.MountConcurrency)
}

func TestExitCode(t *testing.T) {
	var ec cli.ExitCoder
	require.True(t, errors.As(exitCode(fmt.Errorf("wrapped: %w", clusterfx.ErrRemoved)), &ec))
	require.Equal(t, exitRemoved, ec.ExitCode())

	other := errors.New("bind failed")
	require.Equal(t, other, exitCode(other))
	require.NoError(t, exitCode(nil))
}

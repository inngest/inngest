// Package clusterfx manages the lifecycle of a State Store cluster node,
// wiring its TCP transport, control-plane coordinator (embedded HashiCorp Raft
// or remote coordinator), autonomous reconciliation controller, storage node,
// and HTTP health/readiness/metrics server.
package clusterfx

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
	"github.com/inngest/inngest/pkg/clusternet"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/admin"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/raftcoord"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/service/servicefx"
	"go.uber.org/fx"
)

// Supported values for Config.Metrics.
const (
	MetricsNone       = "none"
	MetricsPrometheus = "prometheus"
	MetricsOTLP       = "otlp"
)

const (
	defaultDrainTimeout      = 30 * time.Second
	bootstrapPollPeriod      = 50 * time.Millisecond
	readyPollPeriod          = 15 * time.Millisecond
	defaultRunPollPeriod     = 250 * time.Millisecond
	queueBulkHandlerHeadroom = 512
)

// ErrRemoved is returned by Run when the node is marked removed in the cluster
// routing table.
var ErrRemoved = errors.New("clusterfx: node was removed from cluster")

var allShardKindSet = cluster.NewShardKindSet(
	cluster.ShardKindRun,
	cluster.ShardKindIdem,
	cluster.ShardKindKV,
	cluster.ShardKindQueue,
)

// PeerConfig describes one Raft cluster member in the initial bootstrap
// topology.
type PeerConfig struct {
	ID       string
	RaftAddr string
	Addr     string
	AZ       string
	Voter    bool
}

// Config configures one State Store cluster node.
type Config struct {
	// NodeID uniquely identifies this node in the routing table and Raft
	// cluster. Required.
	NodeID string
	// AZ is the availability zone advertised for this node.
	AZ string
	// ShardKinds is the set of shard kinds that this node accepts replicas
	// of.  the zero value accepts every kind.
	ShardKinds cluster.ShardKindSet
	// BootID uniquely identifies this process incarnation. When empty,
	// cluster.Node generates a monotonic boot identifier.
	BootID string

	// BindAddr is the TCP address on which the cluster RPC transport listens.
	// Required.
	BindAddr string
	// AdvertiseAddr is the routable cluster RPC address advertised to peers
	// and clients. Defaults to the bound listener address when empty.
	AdvertiseAddr string
	// RaftAddr is the TCP address for the embedded HashiCorp Raft transport.
	// Either RaftAddr (for an embedded Raft coordinator node) or Seeds (for a
	// non-voter storage node) must be set.
	RaftAddr string
	// HTTPAddr is the TCP address for the HTTP server serving /health, /ready,
	// /metrics, JSON /debug/* inspection endpoints, and optional /debug/pprof.
	// Empty disables the HTTP server. When AuthToken or AcceptedAuthTokens is
	// configured, /debug/* endpoints require a matching Bearer or
	// X-Statestore-Auth-Token header.
	HTTPAddr string
	// DisableDebugHTTP disables registering the JSON /debug/* inspection
	// endpoints on HTTPAddr (/health, /ready, and /metrics remain unaffected).
	DisableDebugHTTP bool
	// Pprof enables /debug/pprof endpoints on HTTPAddr.
	Pprof bool
	// Metrics controls metrics exposition (MetricsNone, MetricsPrometheus, or
	// MetricsOTLP). Empty defaults to MetricsPrometheus.
	Metrics string

	// DataDir is the root directory for the node's shared WAL, per-shard cold
	// and aux files, and Raft log/snapshot state. Required.
	DataDir string
	// WALDir optionally overrides the shared WAL directory (defaults to
	// filepath.Join(DataDir, "wal")).
	WALDir string
	// InMemoryRaft stores Raft logs and snapshots in memory instead of on disk.
	InMemoryRaft bool

	// Seeds lists cluster RPC addresses of voter nodes used by non-voter
	// storage nodes (via cluster.RemoteCoordinator).
	Seeds []string
	// Join lists seed addresses (static IP:port, DNS A/AAAA host:port, or DNS
	// SRV names) used by Raft voter nodes for automatic peer discovery and
	// cluster joining.
	Join []string
	// DNSResolver optionally overrides net.DefaultResolver for DNS A/AAAA and
	// SRV seed resolution during Raft discovery.
	DNSResolver clusternet.DNSResolver
	// DiscoveryInterval controls how often unclustered Raft nodes retry seed
	// discovery. Zero uses the raftcoord default.
	DiscoveryInterval time.Duration
	// DiscoveryTimeout bounds each discovery and join RPC round. Zero uses the
	// raftcoord default.
	DiscoveryTimeout time.Duration
	// Peers lists the static Raft bootstrap membership for voter nodes. When
	// empty on a voter node with NoBootstrap == false and Join empty, the node
	// bootstraps a single-voter cluster containing itself.
	Peers []PeerConfig
	// NoBootstrap skips Raft bootstrap on startup so the node can be added to
	// an existing Raft cluster as a learner/voter.
	NoBootstrap bool

	// ShardCount is the number of run shards to initialize on cluster
	// bootstrap. At least one of ShardCount, IdemShardCount, KVShardCount, or
	// QueueShardCount must be > 0 on a bootstrap node (when NoBootstrap is
	// false and Join and Seeds are empty).
	ShardCount int
	// IdemShardCount is the number of idempotency shards to initialize on
	// cluster bootstrap.
	IdemShardCount int
	// IdemPebbleCacheBytes is the shared Pebble block cache size in bytes
	// across disk-backed idempotency shards mounted on this node. Zero defaults
	// to cluster.DefaultIdemPebbleCacheBytes (128 MiB).
	IdemPebbleCacheBytes int64
	// KVShardCount is the number of KV shards to initialize on cluster
	// bootstrap. Zero disables KV shards.
	KVShardCount int
	// KVCacheBytes is the shared Pebble block and memtable cache size in bytes
	// across all KV shards and queue cold indexes mounted on this node. Zero
	// defaults to cluster.DefaultKVCacheBytes (1 GiB).
	KVCacheBytes int64
	// KVMemTableBytes is the per-shard Pebble memtable size in bytes for
	// mounted KV shards. Zero defaults to cluster.DefaultKVMemTableBytes (20 MiB).
	KVMemTableBytes int
	// KVUseMemEngine mounts KV shards with an in-memory backend instead of
	// Pebble (intended for tests and deterministic simulation).
	KVUseMemEngine bool
	// QueueShardCount is the number of queue shards to initialize on cluster
	// bootstrap. Zero disables queue shards.
	QueueShardCount int
	// QueueColdIndexMemTableBytes is the per-shard Pebble memtable size in
	// bytes for mounted queue shard cold indexes. Zero defaults to
	// cluster.DefaultQueueColdIndexMemTableBytes (4 MiB).
	QueueColdIndexMemTableBytes int
	// QueueUseMemColdIndex mounts queue shards with an in-memory cold index
	// instead of Pebble (intended for tests and deterministic simulation).
	QueueUseMemColdIndex bool
	// QueueUseMemCold mounts queue shards with an in-memory cold store instead
	// of disk-backed files (intended for tests and deterministic simulation).
	QueueUseMemCold bool
	// QueueArenaMaxBytes caps each mounted queue shard's off-heap user-data
	// arena in bytes. Zero defaults to queueengine.DefaultQueueArenaMaxBytes
	// (256 MiB); negative explicitly disables the cap (unlimited).
	QueueArenaMaxBytes int64
	// QueueReadyHubMaxEntries caps ready+deferred entries across mounted queue
	// shards' ReadyHubs. Zero defaults to queueengine.DefaultReadyHubMaxEntries
	// (100,000).
	QueueReadyHubMaxEntries int
	// QueueReadyHubMaxEntriesPerScope caps ready+deferred entries per L4 scope
	// in each mounted queue shard's ReadyHub. Zero defaults to
	// queueengine.DefaultReadyHubMaxEntriesPerScope (10,000).
	QueueReadyHubMaxEntriesPerScope int
	// ClaimWorkLimit is the node-wide cap on concurrent ClaimWork long-poll
	// RPCs. Zero defaults to cluster.DefaultClaimWorkLimit (512).
	ClaimWorkLimit int
	// ReplicationFactor is the per-shard replication factor (1, 2, or 3).
	// When any initial shard count is > 0 and ReplicationFactor == 0, it
	// defaults to cluster.DefaultRF (2) if BootstrapExpect >= 2, or 1 for
	// single-node clusters.
	ReplicationFactor int
	// BootstrapExpect is the number of live registered nodes the Raft leader
	// waits for before proposing CmdInit. When zero and any initial shard
	// count is > 0, it defaults to max(1, len(Peers)).
	BootstrapExpect int

	// KeyTTL is the retention TTL for idempotency keys and tombstones across
	// all mounted shards. Required (> 0).
	KeyTTL time.Duration
	// ClaimTTL is deprecated and ignored; durable per-run claim leases were
	// removed from the Run engine.
	ClaimTTL time.Duration

	// Run engine sizing and maintenance tuning forwarded to cluster.NodeConfig.
	// Zero values use engine/node defaults; negative RunMaintInterval disables
	// background maintenance on mounted Run shards.
	RunMaxRuns          int
	RunIndexSprigs      int
	RunArenaBytes       int
	RunFlushAge         time.Duration
	RunHighWaterMark    float64
	RunMaintInterval    time.Duration
	RunIndexBudgetBytes int64

	// Node-wide memory planning and dynamic per-shard cap rebalancing budgets.
	// Zero values derive safe defaults from NodeMemoryTotalBytes (or
	// cluster.DetectSystemMemoryBytes() when NodeMemoryTotalBytes == 0).
	// NodeStagingBudgetBytes is accounted against Go heap reservations for
	// startup memory-fit validation.
	NodeMemoryTotalBytes      int64
	NodeRunArenaBudgetBytes   int64
	NodeQueueArenaBudgetBytes int64
	NodeTailBudgetBytes       int64
	NodeStagingBudgetBytes    int64
	// ApplyProcessGoMemLimit applies the planned GOMEMLIMIT process-wide via
	// debug.SetMemoryLimit on Start (unless the GOMEMLIMIT env var is set).
	// Defaults to false for embedded/library Store instances so tests and
	// multi-node harnesses do not mutate process-wide runtime limits; enabled
	// automatically by clusterfx.Run().
	ApplyProcessGoMemLimit bool

	// Shared WAL pending-byte and disk-headroom admission controls.
	// WALMaxPendingBytes defaults to cluster.DefaultWALMaxPendingBytes (64 MiB);
	// negative disables the WAL pending-byte cap. Disk admission defaults to ON
	// (MinFreeDiskBytes = max(2 GiB, 2*WALSegmentBytes), 90% reject / 85%
	// recover, 500ms probe interval) unless DisableDiskAdmission is set.
	WALMaxPendingBytes   int64
	DisableDiskAdmission bool
	MinFreeDiskBytes     uint64
	DiskRejectUsedPct    int
	DiskRecoverUsedPct   int
	DiskProbeInterval    time.Duration

	// Tuning options forwarded to the underlying node, controller, and Raft
	// coordinator. Zero values use package defaults.
	ReportInterval             time.Duration
	AckTimeout                 time.Duration
	DrainTimeout               time.Duration
	LeaseTTL                   time.Duration
	MaxDrift                   time.Duration
	StepInterval               time.Duration
	MetricsInterval            time.Duration
	WALSegmentBytes            int64
	WALDelay                   time.Duration
	StuckFenceEscalateBytes    int64
	StuckFenceEscalateAfter    time.Duration
	DisableLZ4WAL              bool
	TopKSampleRate             int64
	MaxConcurrentCatchups      int
	MountConcurrency           int
	ReplMaxInFlightBatches     int
	ReplMaxInFlightBulkBatches int
	ReplMaxInFlightBytes       int
	ReplMaxBulkBatchBytes      int
	EngineOpts                 []engine.Option
	TuneRaft                   func(*raft.Config)
	SkipDrain                  bool

	// Transport security configuration for the cluster RPC TCP transport and
	// embedded HashiCorp Raft transport.
	AuthToken          string
	AcceptedAuthTokens []string
	TLSConfig          *tls.Config
	ServerTLS          *tls.Config
	ClientTLS          *tls.Config
	RaftServerTLS      *tls.Config
	RaftClientTLS      *tls.Config
	LoopbackOnly       bool

	// Clock optionally injects a custom sys.Clock (defaults to real clock).
	Clock sys.Clock
	// Logger receives structured lifecycle logs. Defaults to the stdlib logger.
	Logger logger.Logger
}

// Validate checks cfg for missing required fields and invalid combinations.
func (c Config) Validate() error {
	if c.NodeID == "" {
		return errors.New("clusterfx: NodeID is required")
	}
	// a Raft server ID is the node ID, '@' and the store generation.
	if strings.Contains(c.NodeID, "@") {
		return fmt.Errorf("clusterfx: NodeID %q must not contain '@'", c.NodeID)
	}
	if c.BindAddr == "" {
		return errors.New("clusterfx: BindAddr is required")
	}
	if c.RaftAddr == "" && len(c.Seeds) == 0 {
		return errors.New("clusterfx: RaftAddr or Seeds is required")
	}
	if len(c.Join) > 0 && c.RaftAddr == "" {
		return errors.New("clusterfx: Join requires RaftAddr")
	}
	if c.DataDir == "" {
		return errors.New("clusterfx: DataDir is required")
	}
	if c.KeyTTL <= 0 || c.KeyTTL.Milliseconds() <= 0 {
		return fmt.Errorf("clusterfx: KeyTTL must be > 0 (got %v): %w", c.KeyTTL, statestore.ErrInvalidArg)
	}
	if c.RunMaxRuns < 0 {
		return fmt.Errorf("clusterfx: RunMaxRuns must be >= 0 (got %d): %w", c.RunMaxRuns, statestore.ErrInvalidArg)
	}
	if c.RunIndexSprigs < 0 {
		return fmt.Errorf("clusterfx: RunIndexSprigs must be >= 0 (got %d): %w", c.RunIndexSprigs, statestore.ErrInvalidArg)
	}
	if c.RunArenaBytes < 0 {
		return fmt.Errorf("clusterfx: RunArenaBytes must be >= 0 (got %d): %w", c.RunArenaBytes, statestore.ErrInvalidArg)
	}
	if c.RunFlushAge < 0 {
		return fmt.Errorf("clusterfx: RunFlushAge must be >= 0 (got %v): %w", c.RunFlushAge, statestore.ErrInvalidArg)
	}
	if math.IsNaN(c.RunHighWaterMark) || c.RunHighWaterMark < 0 || c.RunHighWaterMark > 1 {
		return fmt.Errorf("clusterfx: RunHighWaterMark must be in [0, 1] (got %v): %w", c.RunHighWaterMark, statestore.ErrInvalidArg)
	}
	if c.RunIndexBudgetBytes < 0 {
		return fmt.Errorf("clusterfx: RunIndexBudgetBytes must be >= 0 (got %d): %w", c.RunIndexBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.NodeMemoryTotalBytes < 0 {
		return fmt.Errorf("clusterfx: NodeMemoryTotalBytes must be >= 0 (got %d): %w", c.NodeMemoryTotalBytes, statestore.ErrInvalidArg)
	}
	if c.NodeRunArenaBudgetBytes < 0 {
		return fmt.Errorf("clusterfx: NodeRunArenaBudgetBytes must be >= 0 (got %d): %w", c.NodeRunArenaBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.NodeQueueArenaBudgetBytes < 0 {
		return fmt.Errorf("clusterfx: NodeQueueArenaBudgetBytes must be >= 0 (got %d): %w", c.NodeQueueArenaBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.NodeTailBudgetBytes < 0 {
		return fmt.Errorf("clusterfx: NodeTailBudgetBytes must be >= 0 (got %d): %w", c.NodeTailBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.NodeStagingBudgetBytes < 0 {
		return fmt.Errorf("clusterfx: NodeStagingBudgetBytes must be >= 0 (got %d): %w", c.NodeStagingBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.QueueReadyHubMaxEntries < 0 {
		return fmt.Errorf("clusterfx: QueueReadyHubMaxEntries must be >= 0 (got %d): %w", c.QueueReadyHubMaxEntries, statestore.ErrInvalidArg)
	}
	if c.QueueReadyHubMaxEntriesPerScope < 0 {
		return fmt.Errorf("clusterfx: QueueReadyHubMaxEntriesPerScope must be >= 0 (got %d): %w", c.QueueReadyHubMaxEntriesPerScope, statestore.ErrInvalidArg)
	}
	if c.DiskRejectUsedPct < 0 || c.DiskRejectUsedPct == 1 || c.DiskRejectUsedPct >= 100 {
		return fmt.Errorf("clusterfx: DiskRejectUsedPct must be 0 or in [2, 99] (got %d): %w", c.DiskRejectUsedPct, statestore.ErrInvalidArg)
	}
	if c.DiskRecoverUsedPct < 0 || c.DiskRecoverUsedPct >= 100 {
		return fmt.Errorf("clusterfx: DiskRecoverUsedPct must be in [0, 99] (got %d): %w", c.DiskRecoverUsedPct, statestore.ErrInvalidArg)
	}
	effRejectPct := c.DiskRejectUsedPct
	if effRejectPct == 0 {
		effRejectPct = cluster.DefaultDiskRejectUsedPct
	}
	if c.DiskRecoverUsedPct > 0 && c.DiskRecoverUsedPct >= effRejectPct {
		return fmt.Errorf("clusterfx: DiskRecoverUsedPct (%d) must be < DiskRejectUsedPct (%d): %w", c.DiskRecoverUsedPct, effRejectPct, statestore.ErrInvalidArg)
	}
	if c.DiskProbeInterval < 0 {
		return fmt.Errorf("clusterfx: DiskProbeInterval must be >= 0 (got %v): %w", c.DiskProbeInterval, statestore.ErrInvalidArg)
	}
	switch c.Metrics {
	case "", MetricsNone, MetricsPrometheus, MetricsOTLP:
	default:
		return fmt.Errorf("clusterfx: metrics must be %q, %q, or %q, got %q", MetricsNone, MetricsPrometheus, MetricsOTLP, c.Metrics)
	}
	if !c.ShardKinds.Valid() {
		return fmt.Errorf("clusterfx: ShardKinds %#x contains an unknown shard kind", uint32(c.ShardKinds))
	}
	if c.ShardCount < 0 {
		return fmt.Errorf("clusterfx: ShardCount must be >= 0, got %d", c.ShardCount)
	}
	if c.IdemShardCount < 0 {
		return fmt.Errorf("clusterfx: IdemShardCount must be >= 0, got %d", c.IdemShardCount)
	}
	if c.IdemPebbleCacheBytes < 0 {
		return fmt.Errorf("clusterfx: IdemPebbleCacheBytes must be >= 0 (got %d): %w", c.IdemPebbleCacheBytes, statestore.ErrInvalidArg)
	}
	if c.ShardCount > 0 && c.IdemShardCount == 0 {
		return fmt.Errorf("clusterfx: Run shards (ShardCount=%d) require IdemShardCount > 0: %w", c.ShardCount, statestore.ErrInvalidArg)
	}
	if c.KVShardCount < 0 {
		return fmt.Errorf("clusterfx: KVShardCount must be >= 0, got %d", c.KVShardCount)
	}
	if c.KVCacheBytes < 0 {
		return fmt.Errorf("clusterfx: KVCacheBytes must be >= 0, got %d", c.KVCacheBytes)
	}
	if c.ReplMaxInFlightBatches < 0 {
		return fmt.Errorf("clusterfx: ReplMaxInFlightBatches must be >= 0, got %d", c.ReplMaxInFlightBatches)
	}
	if c.ReplMaxInFlightBulkBatches < 0 {
		return fmt.Errorf("clusterfx: ReplMaxInFlightBulkBatches must be >= 0, got %d", c.ReplMaxInFlightBulkBatches)
	}
	if c.ReplMaxInFlightBytes < 0 {
		return fmt.Errorf("clusterfx: ReplMaxInFlightBytes must be >= 0, got %d", c.ReplMaxInFlightBytes)
	}
	if c.ReplMaxBulkBatchBytes < 0 {
		return fmt.Errorf("clusterfx: ReplMaxBulkBatchBytes must be >= 0, got %d", c.ReplMaxBulkBatchBytes)
	}
	if err := cluster.ValidateKVMemTableBytes(c.KVMemTableBytes); err != nil {
		return fmt.Errorf("clusterfx: %w", err)
	}
	if c.QueueShardCount < 0 {
		return fmt.Errorf("clusterfx: QueueShardCount must be >= 0, got %d", c.QueueShardCount)
	}
	if err := cluster.ValidateQueueColdIndexMemTableBytes(c.QueueColdIndexMemTableBytes); err != nil {
		return fmt.Errorf("clusterfx: %w", err)
	}
	if c.ClaimWorkLimit < 0 {
		return fmt.Errorf("clusterfx: ClaimWorkLimit must be >= 0, got %d", c.ClaimWorkLimit)
	}
	if c.ReplicationFactor < 0 || c.ReplicationFactor > 3 {
		return fmt.Errorf("clusterfx: ReplicationFactor must be between 0 and 3, got %d", c.ReplicationFactor)
	}
	if c.BootstrapExpect < 0 {
		return fmt.Errorf("clusterfx: BootstrapExpect must be >= 0, got %d", c.BootstrapExpect)
	}
	if c.RaftAddr != "" && !c.NoBootstrap && c.BootstrapExpect > 1 && len(c.Peers) == 0 && len(c.Join) == 0 {
		return fmt.Errorf("clusterfx: BootstrapExpect (%d) > 1 requires Peers or Join (or NoBootstrap) to avoid split-brain single-node bootstrap", c.BootstrapExpect)
	}
	if !c.NoBootstrap && len(c.Join) == 0 && len(c.Seeds) == 0 && c.effectiveBootstrapExpect() > 0 && !c.hasBootstrapShards() {
		return fmt.Errorf("clusterfx: bootstrap node requires at least one shard (set ShardCount, IdemShardCount, KVShardCount, or QueueShardCount, or set NoBootstrap/Join/Seeds to join an existing cluster): %w", statestore.ErrInvalidArg)
	}
	if c.hasBootstrapShards() && ((c.RaftAddr != "" && !c.NoBootstrap) || c.BootstrapExpect > 0) {
		expect := c.effectiveBootstrapExpect()
		rf := c.effectiveRF()
		if expect < rf {
			return fmt.Errorf("clusterfx: BootstrapExpect (%d) must be >= ReplicationFactor (%d)", expect, rf)
		}
	}
	if c.ShardKinds.Accepts(cluster.ShardKindIdem) && (c.IdemShardCount > 0 || c.IdemPebbleCacheBytes > 0) {
		idemReplicas := c.estimateReplicasPerNode(c.IdemShardCount)
		idemCacheBytes, err := c.resolvedIdemPebbleCacheBytes()
		if err != nil {
			return fmt.Errorf("clusterfx: %w", err)
		}
		if err := cluster.ValidateIdemPebbleCacheBudget(
			idemCacheBytes,
			cluster.DefaultMinIdemBlockCacheBytes,
			idemReplicas,
			cluster.DefaultIdemPebbleMemTableBytes,
		); err != nil {
			return fmt.Errorf("clusterfx: %w", err)
		}
	}
	_, resolvedRunIndexBudget, err := c.planNodeMemoryBudget()
	if err != nil {
		return fmt.Errorf("clusterfx: %w", err)
	}
	if c.ShardKinds.Accepts(cluster.ShardKindRun) {
		effectiveBudget := resolvedRunIndexBudget
		if effectiveBudget == 0 {
			effectiveBudget = cluster.DefaultAutoRunIndexBudgetBytes()
		}
		opts := make([]engine.Option, 0, len(c.EngineOpts)+4)
		opts = append(opts, c.EngineOpts...)
		if effectiveBudget > 0 {
			opts = append(opts, engine.WithRunIndexBudget(engine.NewRunIndexBudget(effectiveBudget)))
		}
		if c.RunMaxRuns > 0 {
			opts = append(opts, engine.WithMaxRuns(c.RunMaxRuns))
		}
		if c.RunIndexSprigs > 0 {
			opts = append(opts, engine.WithNumSprigs(c.RunIndexSprigs))
		}
		if c.RunArenaBytes > 0 {
			opts = append(opts, engine.WithArenaBytes(c.RunArenaBytes))
		}
		maxRuns, initialRuns, numSprigs, arenaBytes := engine.ResolveRunIndexSizing(opts...)
		if _, err := engine.EstimateInitialRunIndexBytes(maxRuns, initialRuns, numSprigs); err != nil {
			return fmt.Errorf("clusterfx: invalid run index sizing: %v: %w", err, statestore.ErrInvalidArg)
		}
		if err := engine.ValidateArenaBytes(arenaBytes); err != nil {
			return fmt.Errorf("clusterfx: %w", err)
		}
		if effectiveBudget > 0 {
			estReplicas := c.estimateRunReplicasPerNode()
			if estReplicas < 1 {
				estReplicas = 1
			}
			if err := cluster.ValidateRunIndexBudgetWithInitial(
				effectiveBudget,
				maxRuns,
				initialRuns,
				numSprigs,
				estReplicas,
			); err != nil {
				return fmt.Errorf("clusterfx: %w", err)
			}
		}
	} else {
		if c.RunMaxRuns > 0 || c.RunIndexSprigs > 0 {
			if _, err := engine.EstimateRunIndexBytes(c.RunMaxRuns, c.RunIndexSprigs); err != nil {
				return fmt.Errorf("clusterfx: invalid run index sizing: %v: %w", err, statestore.ErrInvalidArg)
			}
		}
		if c.RunArenaBytes > 0 {
			if err := engine.ValidateArenaBytes(c.RunArenaBytes); err != nil {
				return fmt.Errorf("clusterfx: %w", err)
			}
		}
	}
	var kvReplicas, queueReplicas int
	if c.KVShardCount > 0 && !c.KVUseMemEngine && c.ShardKinds.Accepts(cluster.ShardKindKV) {
		kvReplicas = c.estimateKVReplicasPerNode()
	}
	if c.QueueShardCount > 0 && !c.QueueUseMemColdIndex && c.ShardKinds.Accepts(cluster.ShardKindQueue) {
		queueReplicas = c.estimateQueueReplicasPerNode()
	}
	if kvReplicas > 0 || queueReplicas > 0 {
		cacheBytes, err := c.resolvedKVCacheBytes()
		if err != nil {
			return fmt.Errorf("clusterfx: %w", err)
		}
		kvMemTableBytes := c.KVMemTableBytes
		if kvMemTableBytes == 0 {
			kvMemTableBytes = cluster.DefaultKVMemTableBytes
		}
		queueMemTableBytes := c.QueueColdIndexMemTableBytes
		if queueMemTableBytes == 0 {
			queueMemTableBytes = cluster.DefaultQueueColdIndexMemTableBytes
		}
		if err := cluster.ValidateSharedPebbleCacheBudget(
			cacheBytes,
			cluster.DefaultMinKVBlockCacheBytes,
			kvReplicas,
			int64(kvMemTableBytes),
			queueReplicas,
			int64(queueMemTableBytes),
		); err != nil {
			return fmt.Errorf("clusterfx: %w", err)
		}
	}
	if c.ReportInterval < 0 {
		return fmt.Errorf("clusterfx: ReportInterval must be >= 0, got %v", c.ReportInterval)
	}
	if c.AckTimeout < 0 {
		return fmt.Errorf("clusterfx: AckTimeout must be >= 0, got %v", c.AckTimeout)
	}
	if c.DrainTimeout < 0 {
		return fmt.Errorf("clusterfx: DrainTimeout must be >= 0, got %v", c.DrainTimeout)
	}
	if c.LeaseTTL < 0 {
		return fmt.Errorf("clusterfx: LeaseTTL must be >= 0, got %v", c.LeaseTTL)
	}
	if c.MaxDrift < 0 {
		return fmt.Errorf("clusterfx: MaxDrift must be >= 0, got %v", c.MaxDrift)
	}
	if c.StepInterval < 0 {
		return fmt.Errorf("clusterfx: StepInterval must be >= 0, got %v", c.StepInterval)
	}
	if c.DiscoveryInterval < 0 {
		return fmt.Errorf("clusterfx: DiscoveryInterval must be >= 0, got %v", c.DiscoveryInterval)
	}
	if c.DiscoveryTimeout < 0 {
		return fmt.Errorf("clusterfx: DiscoveryTimeout must be >= 0, got %v", c.DiscoveryTimeout)
	}
	if c.MetricsInterval < 0 {
		return fmt.Errorf("clusterfx: MetricsInterval must be >= 0, got %v", c.MetricsInterval)
	}
	if c.WALSegmentBytes < 0 {
		return fmt.Errorf("clusterfx: WALSegmentBytes must be >= 0, got %d", c.WALSegmentBytes)
	}
	if c.WALDelay < 0 {
		return fmt.Errorf("clusterfx: WALDelay must be >= 0, got %s", c.WALDelay)
	}
	if c.TopKSampleRate < 0 {
		return fmt.Errorf("clusterfx: TopKSampleRate must be >= 0, got %d", c.TopKSampleRate)
	}
	if c.MaxConcurrentCatchups < 0 {
		return fmt.Errorf("clusterfx: MaxConcurrentCatchups must be >= 0 (got %d): %w", c.MaxConcurrentCatchups, statestore.ErrInvalidArg)
	}
	if c.MountConcurrency < 0 {
		return fmt.Errorf("clusterfx: MountConcurrency must be >= 0 (got %d): %w", c.MountConcurrency, statestore.ErrInvalidArg)
	}
	if c.LoopbackOnly {
		if !tcp.IsLoopbackAddr(c.BindAddr) {
			return fmt.Errorf("clusterfx: %w: BindAddr %q", tcp.ErrLoopbackOnly, c.BindAddr)
		}
		if c.AdvertiseAddr != "" && !tcp.IsLoopbackAddr(c.AdvertiseAddr) {
			return fmt.Errorf("clusterfx: %w: AdvertiseAddr %q", tcp.ErrLoopbackOnly, c.AdvertiseAddr)
		}
		if c.RaftAddr != "" && !tcp.IsLoopbackAddr(c.RaftAddr) {
			return fmt.Errorf("clusterfx: %w: RaftAddr %q", tcp.ErrLoopbackOnly, c.RaftAddr)
		}
		if c.HTTPAddr != "" && !tcp.IsLoopbackAddr(c.HTTPAddr) {
			return fmt.Errorf("clusterfx: %w: HTTPAddr %q", tcp.ErrLoopbackOnly, c.HTTPAddr)
		}
	}
	if c.AuthToken == "" && len(c.AcceptedAuthTokens) > 0 {
		return errors.New("clusterfx: AcceptedAuthTokens requires AuthToken")
	}
	if c.RaftAddr != "" {
		raftSrv := cmp.Or(c.RaftServerTLS, c.ServerTLS, c.TLSConfig)
		raftCli := cmp.Or(c.RaftClientTLS, c.ClientTLS, c.TLSConfig)
		if err := raftcoord.ValidateRaftMTLS(raftSrv, raftCli); err != nil {
			return fmt.Errorf("clusterfx: %w", err)
		}
	}
	for i, p := range c.Peers {
		if p.ID == "" {
			return fmt.Errorf("clusterfx: Peers[%d].ID is required", i)
		}
		if strings.Contains(p.ID, "@") {
			return fmt.Errorf("clusterfx: Peers[%d].ID %q must not contain '@'", i, p.ID)
		}
		if p.RaftAddr == "" {
			return fmt.Errorf("clusterfx: Peers[%d].RaftAddr is required", i)
		}
		if len(c.Join) == 0 && !c.NoBootstrap && p.ID != c.NodeID && p.Addr == "" {
			return fmt.Errorf("clusterfx: Peers[%d].Addr is required for peer %q when using static Peers", i, p.ID)
		}
	}
	return nil
}

func (c Config) hasBootstrapShards() bool {
	return c.ShardCount > 0 || c.IdemShardCount > 0 || c.KVShardCount > 0 || c.QueueShardCount > 0
}

func (c Config) effectiveBootstrapExpect() int {
	if c.BootstrapExpect > 0 {
		return c.BootstrapExpect
	}
	if len(c.Peers) > 0 {
		return len(c.Peers)
	}
	return 1
}

func (c Config) effectiveRF() int {
	if c.ReplicationFactor > 0 {
		return c.ReplicationFactor
	}
	if c.effectiveBootstrapExpect() >= cluster.DefaultRF {
		return cluster.DefaultRF
	}
	return 1
}

func (c Config) isRoleScoped() bool {
	return c.ShardKinds != 0 && c.ShardKinds != allShardKindSet
}

func (c Config) estimateRunReplicasPerNode() int {
	if c.ShardCount <= 0 {
		return 0
	}
	if (c.RaftAddr == "" || c.NoBootstrap || len(c.Join) > 0) && c.BootstrapExpect == 0 && len(c.Peers) == 0 {
		return 1
	}
	rf := c.effectiveRF()
	nodes := c.effectiveBootstrapExpect()
	if nodes < rf {
		nodes = rf
	}
	if nodes <= 0 {
		return 1
	}
	est := (c.ShardCount*rf + nodes - 1) / nodes
	if est < 1 {
		est = 1
	}
	return est
}

func (c Config) estimateReplicasPerNode(shardCount int) int {
	if shardCount <= 0 {
		return 0
	}
	// A node joining an existing cluster via Seeds, Join, or NoBootstrap without
	// an explicit cluster size does not know how many capable nodes exist yet.
	// Validate at least one replica here and enforce the exact count at mount time.
	if (c.RaftAddr == "" || c.NoBootstrap || len(c.Join) > 0) && c.BootstrapExpect == 0 && len(c.Peers) == 0 {
		return 1
	}
	// In a heterogeneous role-scoped cluster (ShardKinds restricted to a subset
	// of kinds), BootstrapExpect counts total cluster nodes rather than nodes
	// accepting this shard kind. Conservatively assume this node may host up to
	// one replica per shard of this kind.
	if c.isRoleScoped() {
		return shardCount
	}
	rf := c.effectiveRF()
	nodes := c.effectiveBootstrapExpect()
	if nodes < rf {
		nodes = rf
	}
	if nodes <= 0 {
		return 1
	}
	est := (shardCount*rf + nodes - 1) / nodes
	if est < 1 {
		est = 1
	}
	return est
}

func (c Config) estimateKVReplicasPerNode() int {
	return c.estimateReplicasPerNode(c.KVShardCount)
}

func (c Config) estimateQueueReplicasPerNode() int {
	if c.QueueUseMemColdIndex || !c.ShardKinds.Accepts(cluster.ShardKindQueue) {
		return 0
	}
	return c.estimateReplicasPerNode(c.QueueShardCount)
}

func (c Config) isJoiningUnknownClusterSize() bool {
	return (c.RaftAddr == "" || c.NoBootstrap || len(c.Join) > 0) && c.BootstrapExpect == 0 && len(c.Peers) == 0
}

func (c Config) resolvedIdemPebbleCacheBytes() (int64, error) {
	if c.IdemPebbleCacheBytes > 0 {
		return c.IdemPebbleCacheBytes, nil
	}
	if c.IdemShardCount > 0 && c.ShardKinds.Accepts(cluster.ShardKindIdem) {
		idemReplicas := c.estimateReplicasPerNode(c.IdemShardCount)
		req, err := cluster.RequiredIdemPebbleCacheBytes(
			cluster.DefaultMinIdemBlockCacheBytes,
			idemReplicas,
			cluster.DefaultIdemPebbleMemTableBytes,
		)
		if err != nil {
			return 0, err
		}
		return max(cluster.DefaultIdemPebbleCacheBytes, req), nil
	}
	return cluster.DefaultIdemPebbleCacheBytes, nil
}

func (c Config) resolvedKVCacheBytes() (int64, error) {
	if c.KVCacheBytes > 0 {
		return c.KVCacheBytes, nil
	}
	var kvReplicas, queueReplicas int
	if c.KVShardCount > 0 && !c.KVUseMemEngine && c.ShardKinds.Accepts(cluster.ShardKindKV) {
		kvReplicas = c.estimateKVReplicasPerNode()
	}
	if c.QueueShardCount > 0 && !c.QueueUseMemColdIndex && c.ShardKinds.Accepts(cluster.ShardKindQueue) {
		queueReplicas = c.estimateQueueReplicasPerNode()
	}
	if kvReplicas == 0 && queueReplicas == 0 {
		return cluster.DefaultKVCacheBytes, nil
	}
	kvMemTableBytes := c.KVMemTableBytes
	if kvMemTableBytes == 0 {
		kvMemTableBytes = cluster.DefaultKVMemTableBytes
	}
	queueMemTableBytes := c.QueueColdIndexMemTableBytes
	if queueMemTableBytes == 0 {
		queueMemTableBytes = cluster.DefaultQueueColdIndexMemTableBytes
	}
	req, err := cluster.RequiredSharedPebbleCacheBytes(
		cluster.DefaultMinKVBlockCacheBytes,
		kvReplicas,
		int64(kvMemTableBytes),
		queueReplicas,
		int64(queueMemTableBytes),
	)
	if err != nil {
		return 0, err
	}
	return max(cluster.DefaultKVCacheBytes, req), nil
}

func (c Config) planNodeMemoryBudget() (cluster.NodeMemoryPlan, int64, error) {
	isJoiningUnknown := c.isJoiningUnknownClusterSize()

	var runReplicas, queueReplicas, kvReplicas, idemReplicas int
	if isJoiningUnknown {
		if c.ShardKinds.Accepts(cluster.ShardKindRun) {
			runReplicas = 1
		}
		if c.ShardKinds.Accepts(cluster.ShardKindQueue) {
			queueReplicas = 1
		}
		if c.ShardKinds.Accepts(cluster.ShardKindKV) {
			kvReplicas = 1
		}
		if c.ShardKinds.Accepts(cluster.ShardKindIdem) {
			idemReplicas = 1
		}
	} else {
		if c.ShardCount > 0 && c.ShardKinds.Accepts(cluster.ShardKindRun) {
			runReplicas = c.estimateRunReplicasPerNode()
		}
		if c.QueueShardCount > 0 && c.ShardKinds.Accepts(cluster.ShardKindQueue) {
			queueReplicas = c.estimateReplicasPerNode(c.QueueShardCount)
		}
		if c.KVShardCount > 0 && c.ShardKinds.Accepts(cluster.ShardKindKV) {
			kvReplicas = c.estimateKVReplicasPerNode()
		}
		if c.IdemShardCount > 0 && c.ShardKinds.Accepts(cluster.ShardKindIdem) {
			idemReplicas = c.estimateReplicasPerNode(c.IdemShardCount)
		}
	}

	var kvPebbleReplicas, queuePebbleReplicas int
	if kvReplicas > 0 && !c.KVUseMemEngine {
		kvPebbleReplicas = kvReplicas
	}
	if queueReplicas > 0 && !c.QueueUseMemColdIndex {
		queuePebbleReplicas = queueReplicas
	}

	var kvCacheBytes int64
	if kvPebbleReplicas > 0 || queuePebbleReplicas > 0 ||
		(!c.hasBootstrapShards() && ((!c.KVUseMemEngine && c.ShardKinds.Accepts(cluster.ShardKindKV)) || (!c.QueueUseMemColdIndex && c.ShardKinds.Accepts(cluster.ShardKindQueue)))) {
		resolved, err := c.resolvedKVCacheBytes()
		if err != nil {
			return cluster.NodeMemoryPlan{}, 0, err
		}
		kvCacheBytes = resolved
	}

	var idemCacheBytes int64
	if idemReplicas > 0 || (!c.hasBootstrapShards() && c.ShardKinds.Accepts(cluster.ShardKindIdem)) {
		resolved, err := c.resolvedIdemPebbleCacheBytes()
		if err != nil {
			return cluster.NodeMemoryPlan{}, 0, err
		}
		idemCacheBytes = resolved
	}

	walMaxPending := c.WALMaxPendingBytes
	if walMaxPending < 0 {
		walMaxPending = 0
	} else if walMaxPending == 0 {
		walMaxPending = cluster.DefaultWALMaxPendingBytes
	}

	perShardMaxQueue := c.QueueArenaMaxBytes
	if perShardMaxQueue < 0 {
		perShardMaxQueue = 0
	}

	budgetCfg := cluster.NodeMemoryBudgetConfig{
		NodeTotalBytes:             c.NodeMemoryTotalBytes,
		RunReplicas:                runReplicas,
		QueueReplicas:              queueReplicas,
		KVReplicas:                 kvReplicas,
		IdemReplicas:               idemReplicas,
		NodeRunArenaBudgetBytes:    c.NodeRunArenaBudgetBytes,
		NodeQueueArenaBudgetBytes:  c.NodeQueueArenaBudgetBytes,
		KVCacheBytes:               kvCacheBytes,
		IdemPebbleCacheBytes:       idemCacheBytes,
		NodeTailBudgetBytes:        c.NodeTailBudgetBytes,
		NodeStagingBudgetBytes:     c.NodeStagingBudgetBytes,
		WALMaxPendingBytes:         walMaxPending,
		PerShardMaxRunArenaBytes:   int64(c.RunArenaBytes),
		PerShardMaxQueueArenaBytes: perShardMaxQueue,
		UnknownReplicaCounts:       isJoiningUnknown,
	}

	if !c.ShardKinds.Accepts(cluster.ShardKindRun) {
		plan, err := cluster.PlanNodeMemoryBudget(budgetCfg)
		return plan, 0, err
	}
	if c.RunIndexBudgetBytes > 0 {
		budgetCfg.RunIndexBudgetBytes = c.RunIndexBudgetBytes
		plan, err := cluster.PlanNodeMemoryBudget(budgetCfg)
		return plan, c.RunIndexBudgetBytes, err
	}

	// Auto-derive RunIndexBudgetBytes when not explicitly configured, clamping
	// to remaining off-heap/total headroom (down to MinAutoRunIndexBudgetBytes
	// or initial RunIndex layout needs) so default 4-engine configs fit cleanly
	// while truly undersized RAM still fails validation.
	basePlan, err := cluster.PlanNodeMemoryBudget(budgetCfg)
	if err != nil {
		return cluster.NodeMemoryPlan{}, 0, err
	}
	minRequiredRunIdx := cluster.MinAutoRunIndexBudgetBytes
	if runReplicas > 0 {
		opts := make([]engine.Option, 0, len(c.EngineOpts)+4)
		opts = append(opts, c.EngineOpts...)
		opts = append(opts, engine.WithRunIndexBudget(engine.NewRunIndexBudget(cluster.MinAutoRunIndexBudgetBytes)))
		if c.RunMaxRuns > 0 {
			opts = append(opts, engine.WithMaxRuns(c.RunMaxRuns))
		}
		if c.RunIndexSprigs > 0 {
			opts = append(opts, engine.WithNumSprigs(c.RunIndexSprigs))
		}
		if c.RunArenaBytes > 0 {
			opts = append(opts, engine.WithArenaBytes(c.RunArenaBytes))
		}
		maxRuns, initialRuns, numSprigs, _ := engine.ResolveRunIndexSizing(opts...)
		if perReplica, estErr := engine.EstimateInitialRunIndexBytes(maxRuns, initialRuns, numSprigs); estErr == nil && perReplica > 0 {
			if int64(runReplicas) <= math.MaxInt64/perReplica {
				initTotal := perReplica * int64(runReplicas)
				// Match ValidateRunIndexBudgetWithInitial's 85% soft watermark.
				need := ceilPercentInverse(initTotal, 85)
				if need > minRequiredRunIdx {
					minRequiredRunIdx = need
				}
			}
		}
	}

	var defaultAutoRunIdx int64
	if c.NodeMemoryTotalBytes == 0 {
		defaultAutoRunIdx = cluster.DefaultAutoRunIndexBudgetBytes()
	} else {
		defaultAutoRunIdx = (basePlan.NodeTotalBytes/100)*40 + ((basePlan.NodeTotalBytes%100)*40)/100
		if defaultAutoRunIdx < cluster.MinAutoRunIndexBudgetBytes {
			defaultAutoRunIdx = cluster.MinAutoRunIndexBudgetBytes
		}
	}
	autoRunIdx := defaultAutoRunIdx
	if basePlan.NodeTotalBytes > 0 {
		maxOffHeap := (basePlan.NodeTotalBytes/100)*65 + ((basePlan.NodeTotalBytes%100)*65)/100
		maxTotal := (basePlan.NodeTotalBytes/100)*90 + ((basePlan.NodeTotalBytes%100)*90)/100
		offHeapRoom := maxOffHeap - basePlan.OffHeapReservedBytes
		totalRoom := maxTotal - (basePlan.OffHeapReservedBytes + basePlan.GoHeapReservedBytes)
		room := min(offHeapRoom, totalRoom)
		// Also keep enough remaining RAM for Go so 85% of availForGo stays >= GoHeapReservedBytes
		// and availForGo >= MinGoMemLimitBytes.
		minAvailForGo := max(cluster.MinGoMemLimitBytes, ceilPercentInverse(basePlan.GoHeapReservedBytes, 85))
		goLimitRoom := (basePlan.NodeTotalBytes - basePlan.OffHeapReservedBytes) - minAvailForGo
		room = min(room, goLimitRoom)
		if room >= minRequiredRunIdx {
			if autoRunIdx > room {
				autoRunIdx = room
			}
		} else {
			// Dense multi-engine nodes (e.g. 256x4 on 64 GiB) where Pebble
			// caches + default auto arenas filled 65% still need a healthy
			// RunIndex reservation; PlanNodeMemoryBudget will proportionally
			// scale the auto-derived off-heap arenas to accommodate it and
			// reject startup if any per-shard floor is breached.
			fivePct := (basePlan.NodeTotalBytes/100)*5 + ((basePlan.NodeTotalBytes%100)*5)/100
			target := max(minRequiredRunIdx, min(defaultAutoRunIdx, fivePct))
			budgetCfg.RunIndexBudgetBytes = target
			if plan, planErr := cluster.PlanNodeMemoryBudget(budgetCfg); planErr == nil {
				return plan, target, nil
			}
			autoRunIdx = minRequiredRunIdx
		}
		if autoRunIdx < cluster.MinAutoRunIndexBudgetBytes {
			autoRunIdx = cluster.MinAutoRunIndexBudgetBytes
		}
	}
	budgetCfg.RunIndexBudgetBytes = autoRunIdx
	plan, err := cluster.PlanNodeMemoryBudget(budgetCfg)
	return plan, autoRunIdx, err
}

func ceilPercentInverse(v, pct int64) int64 {
	if v <= 0 || pct <= 0 {
		return 0
	}
	q, r := v/pct, v%pct
	if q > math.MaxInt64/100 {
		return math.MaxInt64
	}
	rem := (r*100 + pct - 1) / pct
	if q*100 > math.MaxInt64-rem {
		return math.MaxInt64
	}
	return q*100 + rem
}

func (c Config) transportConfig(logr logger.Logger) tcp.Config {
	totalShards := c.ShardCount + c.IdemShardCount + c.KVShardCount + c.QueueShardCount
	tcpCfg := tcp.Config{
		TLSConfig:                 c.TLSConfig,
		ServerTLSConfig:           cmp.Or(c.ServerTLS, c.TLSConfig),
		ClientTLSConfig:           cmp.Or(c.ClientTLS, c.TLSConfig),
		AuthToken:                 c.AuthToken,
		AcceptedAuthTokens:        c.AcceptedAuthTokens,
		LoopbackOnly:              c.LoopbackOnly,
		Logger:                    logr,
		MaxConcurrentReplHandlers: max(512, 8*totalShards),
		MaxConcurrentBulkHandlers: max(256, 4*totalShards),
		MaxNodeBulkRecvBytes:      cluster.DefaultNodeBulkRecvBudgetBytes(),
	}
	// Reserve headroom above ClaimWorkLimit on the bulk lane so parked
	// ClaimWork long-polls cannot starve snapshots, catchup, or KV/Queue bulk
	// reads. Only enable when queue shards are configured or the
	// node explicitly advertises Queue in a non-zero ShardKinds set so
	// Run/Idem/KV-only clusters with zero-valued ShardKinds keep the default
	// bulk handler concurrency.
	if c.QueueShardCount > 0 || (c.ShardKinds != 0 && c.ShardKinds.Accepts(cluster.ShardKindQueue)) {
		effectiveClaimWorkLimit := c.ClaimWorkLimit
		if effectiveClaimWorkLimit <= 0 {
			effectiveClaimWorkLimit = cluster.DefaultClaimWorkLimit
		}
		minBulkHandlers := effectiveClaimWorkLimit + queueBulkHandlerHeadroom
		if tcpCfg.MaxConcurrentBulkHandlers < minBulkHandlers {
			tcpCfg.MaxConcurrentBulkHandlers = minBulkHandlers
		}
	}
	return tcpCfg
}

func (c Config) withDefaults() Config {
	if c.Metrics == "" {
		c.Metrics = MetricsPrometheus
	}
	if c.DrainTimeout <= 0 {
		c.DrainTimeout = defaultDrainTimeout
	}
	if c.IdemPebbleCacheBytes == 0 {
		if resolved, err := c.resolvedIdemPebbleCacheBytes(); err == nil && resolved > 0 {
			c.IdemPebbleCacheBytes = resolved
		} else {
			c.IdemPebbleCacheBytes = cluster.DefaultIdemPebbleCacheBytes
		}
	}
	if c.KVCacheBytes == 0 {
		if resolved, err := c.resolvedKVCacheBytes(); err == nil && resolved > 0 {
			c.KVCacheBytes = resolved
		} else {
			c.KVCacheBytes = cluster.DefaultKVCacheBytes
		}
	}
	if c.KVMemTableBytes == 0 {
		c.KVMemTableBytes = cluster.DefaultKVMemTableBytes
	}
	if c.QueueColdIndexMemTableBytes == 0 {
		c.QueueColdIndexMemTableBytes = cluster.DefaultQueueColdIndexMemTableBytes
	}
	if c.QueueArenaMaxBytes == 0 {
		c.QueueArenaMaxBytes = queueengine.DefaultQueueArenaMaxBytes
	}
	if c.QueueReadyHubMaxEntries == 0 {
		c.QueueReadyHubMaxEntries = queueengine.DefaultReadyHubMaxEntries
	}
	if c.QueueReadyHubMaxEntriesPerScope == 0 {
		c.QueueReadyHubMaxEntriesPerScope = queueengine.DefaultReadyHubMaxEntriesPerScope
	}
	if c.WALMaxPendingBytes == 0 {
		c.WALMaxPendingBytes = cluster.DefaultWALMaxPendingBytes
	}
	if c.RunIndexBudgetBytes == 0 && c.ShardKinds.Accepts(cluster.ShardKindRun) {
		if _, resolved, err := c.planNodeMemoryBudget(); err == nil && resolved > 0 {
			c.RunIndexBudgetBytes = resolved
		} else {
			c.RunIndexBudgetBytes = cluster.DefaultAutoRunIndexBudgetBytes()
		}
	}
	if !c.DisableDiskAdmission {
		if c.MinFreeDiskBytes == 0 {
			minFree := cluster.DefaultMinFreeDiskBytes
			if c.WALSegmentBytes > 0 {
				if twoSegs := uint64(c.WALSegmentBytes) * 2; twoSegs > minFree {
					minFree = twoSegs
				}
			}
			c.MinFreeDiskBytes = minFree
		}
		if c.DiskRejectUsedPct == 0 {
			c.DiskRejectUsedPct = cluster.DefaultDiskRejectUsedPct
		}
		if c.DiskRecoverUsedPct == 0 {
			c.DiskRecoverUsedPct = min(cluster.DefaultDiskRecoverUsedPct, max(1, c.DiskRejectUsedPct-5))
		}
		if c.DiskProbeInterval == 0 {
			c.DiskProbeInterval = cluster.DefaultDiskProbeInterval
		}
	}
	if c.ClaimWorkLimit == 0 {
		c.ClaimWorkLimit = cluster.DefaultClaimWorkLimit
	}
	if c.MaxConcurrentCatchups == 0 {
		c.MaxConcurrentCatchups = cluster.DefaultMaxConcurrentCatchups
	}
	if c.Clock == nil {
		c.Clock = sys.NewRealClock()
	}
	return c
}

// ClientTransport returns a *tcp.Transport configured with this Config's client
// TLS, AuthToken, and LoopbackOnly settings for dialing nodes in this cluster.
func (c Config) ClientTransport() *tcp.Transport {
	return tcp.New(tcp.Config{
		ClientTLSConfig: cmp.Or(c.ClientTLS, c.TLSConfig),
		AuthToken:       c.AuthToken,
		LoopbackOnly:    c.LoopbackOnly,
	})
}

// Store manages the full lifecycle of one State Store cluster node.
type Store struct {
	cfg  Config
	logr logger.Logger

	mu            sync.RWMutex
	bindAddr      string
	advertiseAddr string
	httpAddr      string

	tr                         *tcp.Transport
	trCfg                      tcp.Config
	raftCoord                  *raftcoord.RaftCoordinator
	raftCoordPtr               atomic.Pointer[raftcoord.RaftCoordinator]
	coord                      cluster.Coordinator
	ctrl                       *cluster.Controller
	node                       *cluster.Node
	nodePtr                    atomic.Pointer[cluster.Node]
	healthSrv                  *http.Server
	healthDone                 chan struct{}
	runCtx                     context.Context
	runCancel                  context.CancelFunc
	bgWG                       sync.WaitGroup
	startOnce                  sync.Once
	stopOnce                   sync.Once
	started                    chan struct{}
	startedFlag                atomic.Bool
	draining                   atomic.Bool
	closed                     atomic.Bool
	cut                        chan struct{}
	cutOnce                    sync.Once
	metricsMu                  sync.Mutex
	lastQueueClaimWorkRejected uint64
	lastQueueFinalizeRearms    map[uint32]queueRearmSample
	lastQueueRunTracker        map[uint32]queueRunTrackerSample
}

// Module provides a *Store in an Fx application and registers its servicefx
// lifecycle task.
func Module(cfg Config) fx.Option {
	return fx.Module(
		"statestore",
		fx.Provide(func(ctx context.Context) (*Store, error) {
			if cfg.Logger == nil {
				cfg.Logger = logger.StdlibLogger(ctx)
			}
			return New(cfg)
		}),
		servicefx.ProvideTasks(func(s *Store) servicefx.Task {
			return s.task()
		}),
	)
}

// New validates cfg and constructs a Store without opening any network
// listeners or files. Call Start, WaitReady, and Stop to manage its lifecycle.
func New(cfg Config) (*Store, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cfg = cfg.withDefaults()
	logr := cfg.Logger
	if logr == nil {
		logr = logger.StdlibLogger(context.Background())
	}
	return &Store{
		cfg:     cfg,
		logr:    logr,
		started: make(chan struct{}),
		cut:     make(chan struct{}),
	}, nil
}

// NodeID returns this node's configured identifier.
func (s *Store) NodeID() string { return s.cfg.NodeID }

// BindAddr returns the actual bound cluster RPC listener address once started.
func (s *Store) BindAddr() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.bindAddr
}

// AdvertiseAddr returns the advertised cluster RPC address once started.
func (s *Store) AdvertiseAddr() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.advertiseAddr
}

// HTTPAddr returns the actual bound HTTP server address once started, or ""
// when HTTPAddr is disabled.
func (s *Store) HTTPAddr() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.httpAddr
}

// Node returns the underlying storage *cluster.Node once started, or nil before
// Start completes.
func (s *Store) Node() *cluster.Node {
	if !s.startedFlag.Load() {
		return nil
	}
	return s.node
}

// Coordinator returns the active cluster.Coordinator once started, or nil
// before Start completes.
func (s *Store) Coordinator() cluster.Coordinator {
	if !s.startedFlag.Load() {
		return nil
	}
	return s.currentCoord()
}

func (s *Store) currentCoord() cluster.Coordinator {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.coord
}

// RaftCoordinator returns the embedded *raftcoord.RaftCoordinator once started,
// or nil for non-voter storage nodes and before Start completes.
func (s *Store) RaftCoordinator() *raftcoord.RaftCoordinator {
	if !s.startedFlag.Load() {
		return nil
	}
	return s.raftCoord
}

// Controller returns the autonomous *cluster.Controller once started, or nil
// for non-voter storage nodes and before Start completes.
func (s *Store) Controller() *cluster.Controller {
	if !s.startedFlag.Load() {
		return nil
	}
	return s.ctrl
}

// Transport returns the underlying TCP transport once started, or nil before
// Start completes.
func (s *Store) Transport() *tcp.Transport {
	if !s.startedFlag.Load() {
		return nil
	}
	return s.tr
}

// ClientTransport returns a *tcp.Transport pre-configured for dialing this
// store's cluster.
func (s *Store) ClientTransport() *tcp.Transport {
	return s.cfg.ClientTransport()
}

// readySnapshot evaluates readiness through ReadyStatus so the admin debug RPC
// and HTTP /ready report identical readiness and diagnostic details.
func (s *Store) readySnapshot() (bool, map[string]any) {
	st := s.ReadyStatus()
	details := map[string]any{
		"status":          st.Status,
		"started":         st.Started,
		"draining":        st.Draining,
		"closed":          st.Closed,
		"is_leader":       st.IsLeader,
		"table_version":   st.TableVersion,
		"total_shards":    st.TotalShards,
		"assigned_shards": st.AssignedShards,
		"mounted_shards":  st.MountedShards,
		"open_primaries":  st.OpenPrimaries,
	}
	if st.LeaderAddr != "" {
		details["leader_addr"] = st.LeaderAddr
	}
	if st.Reason != "" {
		details["reason"] = st.Reason
	}
	return st.Status == statusReady, details
}

func (s *Store) task() servicefx.Task {
	return servicefx.Task{
		Name:  "statestore",
		Start: s.Start,
		Run:   s.runLoop,
		Stop:  s.Stop,
	}
}

// Start opens the TCP transport, starts the coordinator and controller, opens
// the storage node, starts background bootstrap reconciliation (when configured),
// and starts the HTTP health/readiness/metrics server. On any error, all
// partially opened resources are closed cleanly.
func (s *Store) Start(ctx context.Context) error {
	var startErr error
	startedNow := false
	s.startOnce.Do(func() {
		startedNow = true
		startErr = s.startLocked(ctx)
	})
	if !startedNow {
		return nil
	}
	return startErr
}

func (s *Store) startLocked(ctx context.Context) error {
	if s.closed.Load() {
		return cluster.ErrReplicaClosed
	}

	cfg := s.cfg
	memPlan, _, err := cfg.planNodeMemoryBudget()
	if err != nil {
		return fmt.Errorf("clusterfx: plan node memory budget: %w", err)
	}
	var (
		appliedGoMemLimit    int64
		skippedGoMemLimitEnv bool
	)
	if cfg.ApplyProcessGoMemLimit {
		appliedGoMemLimit, skippedGoMemLimitEnv = cluster.ApplyGoMemLimit(memPlan.RecommendedGoMemLimit)
	}
	s.logr.Info("configured node memory budget",
		"node_id", cfg.NodeID,
		"node_total", memPlan.NodeTotalBytes,
		"off_heap_reserved", memPlan.OffHeapReservedBytes,
		"go_mem_limit", appliedGoMemLimit,
		"recommended_go_mem_limit", memPlan.RecommendedGoMemLimit,
		"apply_process_go_mem_limit", cfg.ApplyProcessGoMemLimit,
		"skipped_env", skippedGoMemLimitEnv,
	)

	if cfg.DataDir != "" {
		if _, err := cluster.EnsureDataDirFormat(cfg.DataDir); err != nil {
			return fmt.Errorf("clusterfx: validate data dir format: %w", err)
		}
	}
	if cfg.WALDir != "" {
		if _, err := cluster.EnsureDataDirFormat(cfg.WALDir); err != nil {
			return fmt.Errorf("clusterfx: validate wal dir format: %w", err)
		}
	}

	tcpCfg := cfg.transportConfig(s.logr.With("component", "transport"))
	s.trCfg = tcpCfg
	tr := tcp.New(tcpCfg)
	s.tr = tr

	boundAddr, err := tr.Listen(cfg.BindAddr, func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if rc := s.raftCoordPtr.Load(); rc != nil {
			respID, respPayload, handled, rpcErr := rc.HandleDiscoveryRPC(rpcCtx, msgID, payload)
			if handled {
				return respID, respPayload, rpcErr
			}
		}
		n := s.nodePtr.Load()
		if n == nil {
			return 0, nil, cluster.ErrPeerUnavailable
		}
		return n.HandleRPC(rpcCtx, msgID, payload)
	})
	if err != nil {
		_ = s.closeAll()
		return fmt.Errorf("clusterfx: listen rpc at %s: %w", cfg.BindAddr, err)
	}

	advertiseAddr := cfg.AdvertiseAddr
	if advertiseAddr == "" {
		advertiseAddr = boundAddr
	}
	s.mu.Lock()
	s.bindAddr = boundAddr
	s.advertiseAddr = advertiseAddr
	s.mu.Unlock()

	isVoter := false
	if cfg.RaftAddr != "" {
		peers := s.buildRaftPeers(advertiseAddr)
		// When joining via dynamic seed discovery without static Peers, this
		// node does not know at startup whether it will be an initial voter or
		// a non-voting learner (Raft reconciliation updates Table.Nodes[].Voter
		// once elected/promoted).
		if len(cfg.Peers) > 0 || len(cfg.Join) == 0 {
			for _, p := range peers {
				if p.ID == cfg.NodeID && p.Voter {
					isVoter = true
					break
				}
			}
		}
		var raftBootstrapExpect int
		if len(cfg.Join) > 0 && !cfg.NoBootstrap {
			raftBootstrapExpect = cfg.BootstrapExpect
		}
		rcfg := raftcoord.Config{
			ID:                cfg.NodeID,
			Addr:              advertiseAddr,
			RaftAddr:          cfg.RaftAddr,
			Peers:             peers,
			NoBootstrap:       cfg.NoBootstrap,
			Join:              cfg.Join,
			BootstrapExpect:   raftBootstrapExpect,
			DNSResolver:       cfg.DNSResolver,
			Transport:         tr,
			DiscoveryInterval: cfg.DiscoveryInterval,
			DiscoveryTimeout:  cfg.DiscoveryTimeout,
			DataDir:           filepath.Join(cfg.DataDir, "raft"),
			InMemory:          cfg.InMemoryRaft,
			Clock:             cfg.Clock,
			LeaseTTL:          cfg.LeaseTTL,
			MaxDrift:          cfg.MaxDrift,
			TLSConfig:         cfg.TLSConfig,
			RaftServerTLS:     cmp.Or(cfg.RaftServerTLS, cfg.ServerTLS, cfg.TLSConfig),
			RaftClientTLS:     cmp.Or(cfg.RaftClientTLS, cfg.ClientTLS, cfg.TLSConfig),
			LoopbackOnly:      cfg.LoopbackOnly,
			Logger:            s.logr.With("component", "raft"),
			MetricsInterval:   cfg.MetricsInterval,
			TuneRaft:          cfg.TuneRaft,
		}
		rc, err := raftcoord.New(rcfg)
		if err != nil {
			_ = s.closeAll()
			return fmt.Errorf("clusterfx: start raft coordinator: %w", err)
		}
		s.raftCoord = rc
		s.raftCoordPtr.Store(rc)
		s.mu.Lock()
		s.coord = rc
		s.mu.Unlock()

		s.ctrl = cluster.NewController(rc, cluster.ControllerConfig{
			Clock:        cfg.Clock,
			LeaseTTL:     cfg.LeaseTTL,
			MaxDrift:     cfg.MaxDrift,
			StepInterval: cfg.StepInterval,
			TransferPrimaryFunc: func(callCtx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
				n := s.nodePtr.Load()
				if n == nil {
					return cluster.ErrNotPrimary
				}
				return n.SendTransferPrimary(callCtx, fromNodeID, shardID, toNodeID, expectedTerm)
			},
			PrimaryShrinkFunc: func(callCtx context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
				n := s.nodePtr.Load()
				if n == nil {
					return cluster.ErrNotPrimary
				}
				return n.SendPrimaryShrink(callCtx, primaryNodeID, shardID, targetNodeID, expectedTerm, expectedEpoch)
			},
		})
	} else {
		rc, err := cluster.NewRemoteCoordinator(cluster.RemoteCoordinatorConfig{
			Transport: tr,
			Seeds:     cfg.Seeds,
			Clock:     cfg.Clock,
		})
		if err != nil {
			_ = s.closeAll()
			return fmt.Errorf("clusterfx: create remote coordinator: %w", err)
		}
		s.mu.Lock()
		s.coord = rc
		s.mu.Unlock()
	}

	nodeRF := 0
	if cfg.ReplicationFactor == 2 || cfg.ReplicationFactor == 3 {
		nodeRF = cfg.ReplicationFactor
	}
	nodeRunArenaBudget := cfg.NodeRunArenaBudgetBytes
	if nodeRunArenaBudget == 0 {
		nodeRunArenaBudget = memPlan.NodeRunArenaBudgetBytes
	}
	nodeQueueArenaBudget := cfg.NodeQueueArenaBudgetBytes
	if nodeQueueArenaBudget == 0 && cfg.QueueArenaMaxBytes >= 0 {
		nodeQueueArenaBudget = memPlan.NodeQueueArenaBudgetBytes
	}
	nodeQueueFinalizeBudget := memPlan.NodeQueueFinalizeBudgetBytes
	nodeTailBudget := cfg.NodeTailBudgetBytes
	if nodeTailBudget == 0 {
		nodeTailBudget = memPlan.NodeTailBudgetBytes
	}
	nodeStagingBudget := cfg.NodeStagingBudgetBytes
	if nodeStagingBudget == 0 {
		nodeStagingBudget = memPlan.NodeStagingBudgetBytes
	}

	nodeCfg := cluster.NodeConfig{
		NodeID:                      cfg.NodeID,
		Addr:                        advertiseAddr,
		AZ:                          cfg.AZ,
		ShardKinds:                  cfg.ShardKinds,
		BootID:                      cfg.BootID,
		Voter:                       isVoter,
		RF:                          nodeRF,
		DataDir:                     cfg.DataDir,
		WALDir:                      cfg.WALDir,
		Clock:                       cfg.Clock,
		Coordinator:                 s.coord,
		Controller:                  s.ctrl,
		Transport:                   tr,
		WALSegmentBytes:                 cfg.WALSegmentBytes,
		WALDelay:                        cfg.WALDelay,
		WALMaxPendingBytes:              cfg.WALMaxPendingBytes,
		NodeMemoryTotalBytes:            cfg.NodeMemoryTotalBytes,
		NodeRunArenaBudgetBytes:         nodeRunArenaBudget,
		NodeQueueArenaBudgetBytes:       nodeQueueArenaBudget,
		NodeQueueFinalizeBudgetBytes:    nodeQueueFinalizeBudget,
		NodeTailBudgetBytes:             nodeTailBudget,
		NodeStagingBudgetBytes:          nodeStagingBudget,
		StuckFenceEscalateBytes:         cfg.StuckFenceEscalateBytes,
		StuckFenceEscalateAfter:         cfg.StuckFenceEscalateAfter,
		DisableLZ4WAL:                   cfg.DisableLZ4WAL,
		ReportInterval:                  cfg.ReportInterval,
		KeyTTL:                          cfg.KeyTTL,
		ClaimTTL:                        cfg.ClaimTTL,
		RunMaxRuns:                      cfg.RunMaxRuns,
		RunIndexSprigs:                  cfg.RunIndexSprigs,
		RunArenaBytes:                   cfg.RunArenaBytes,
		RunFlushAge:                     cfg.RunFlushAge,
		RunHighWaterMark:                cfg.RunHighWaterMark,
		RunMaintInterval:                cfg.RunMaintInterval,
		RunIndexBudgetBytes:             cfg.RunIndexBudgetBytes,
		EngineOpts:                      cfg.EngineOpts,
		IdemPebbleCacheBytes:            cfg.IdemPebbleCacheBytes,
		KVUseMemEngine:                  cfg.KVUseMemEngine,
		KVCacheBytes:                    cfg.KVCacheBytes,
		KVMemTableBytes:                 cfg.KVMemTableBytes,
		QueueUseMemCold:                 cfg.QueueUseMemCold,
		QueueUseMemColdIndex:            cfg.QueueUseMemColdIndex,
		QueueColdIndexMemTableBytes:     cfg.QueueColdIndexMemTableBytes,
		QueueArenaMaxBytes:              cfg.QueueArenaMaxBytes,
		QueueReadyHubMaxEntries:         cfg.QueueReadyHubMaxEntries,
		QueueReadyHubMaxEntriesPerScope: cfg.QueueReadyHubMaxEntriesPerScope,
		ClaimWorkLimit:                  cfg.ClaimWorkLimit,
		MaxConcurrentCatchups:           cfg.MaxConcurrentCatchups,
		MountConcurrency:                cfg.MountConcurrency,
		AckTimeout:                      cfg.AckTimeout,
		TopKSampleRate:                  cfg.TopKSampleRate,
		ReplMaxInFlightBatches:          cfg.ReplMaxInFlightBatches,
		ReplMaxInFlightBulkBatches:      cfg.ReplMaxInFlightBulkBatches,
		ReplMaxInFlightBytes:            cfg.ReplMaxInFlightBytes,
		ReplMaxBulkBatchBytes:           cfg.ReplMaxBulkBatchBytes,
	}
	if !cfg.DisableDiskAdmission {
		nodeCfg.MinFreeDiskBytes = cfg.MinFreeDiskBytes
		nodeCfg.DiskRejectUsedPct = cfg.DiskRejectUsedPct
		nodeCfg.DiskRecoverUsedPct = cfg.DiskRecoverUsedPct
		nodeCfg.DiskProbeInterval = cfg.DiskProbeInterval
	}
	node, err := cluster.NewNode(nodeCfg)
	if err != nil {
		_ = s.closeAll()
		return fmt.Errorf("clusterfx: create storage node: %w", err)
	}
	admin.NewServer(node, s.raftCoord, s.readySnapshot).Register()
	s.node = node
	s.nodePtr.Store(node)

	if err := node.Start(ctx); err != nil {
		_ = s.closeAll()
		return fmt.Errorf("clusterfx: start storage node: %w", err)
	}

	s.runCtx, s.runCancel = context.WithCancel(context.Background())
	if s.ctrl != nil {
		s.ctrl.Start(s.runCtx)
	}
	if s.raftCoord != nil && cfg.hasBootstrapShards() && !cfg.NoBootstrap {
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			s.bootstrapLoop(s.runCtx)
		}()
	}
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		s.metricsLoop(s.runCtx)
	}()

	if err := s.startHealth(); err != nil {
		_ = s.closeAll()
		return err
	}

	s.startedFlag.Store(true)
	close(s.started)

	s.logr.Info("state store node started",
		"node_id", cfg.NodeID,
		"bind_addr", boundAddr,
		"advertise_addr", advertiseAddr,
		"raft_addr", cfg.RaftAddr,
		"http_addr", s.HTTPAddr(),
	)
	return nil
}

func (s *Store) buildRaftPeers(advertiseAddr string) []raftcoord.Peer {
	if len(s.cfg.Peers) == 0 {
		// with Join, discovery finds the voters.  a Peers list with only
		// this node sets the voter target in the routing table to 1, and the
		// leader then never promotes a nonvoter to replace a voter.
		if s.cfg.NoBootstrap || len(s.cfg.Join) > 0 {
			return nil
		}
		return []raftcoord.Peer{{
			ID:       s.cfg.NodeID,
			RaftAddr: s.cfg.RaftAddr,
			Addr:     advertiseAddr,
			Voter:    true,
		}}
	}
	peers := make([]raftcoord.Peer, 0, len(s.cfg.Peers))
	for _, p := range s.cfg.Peers {
		addr := p.Addr
		if p.ID == s.cfg.NodeID && addr == "" {
			addr = advertiseAddr
		}
		peers = append(peers, raftcoord.Peer{
			ID:       p.ID,
			RaftAddr: p.RaftAddr,
			Addr:     addr,
			Voter:    p.Voter,
		})
	}
	return peers
}

// bootstrapLoop watches the routing table and, when this node is the active
// Raft leader and enough nodes have registered, proposes CmdInit to create the
// initial run, idempotency, KV, and queue shards.
func (s *Store) bootstrapLoop(ctx context.Context) {
	expect := s.cfg.effectiveBootstrapExpect()
	rf := s.cfg.effectiveRF()
	tick := time.NewTicker(bootstrapPollPeriod)
	defer tick.Stop()

	for {
		tbl := s.coord.Table()
		if tbl != nil && len(tbl.Shards) > 0 {
			return
		}

		if s.coord.IsLeader() {
			// Prompt local registration immediately once Raft elects a leader
			// rather than waiting for the periodic report interval.
			if tbl == nil || !nodeRegistered(tbl, s.cfg.NodeID) {
				_, _ = s.node.SendReport(ctx)
				tbl = s.coord.Table()
			}
			if tbl != nil && len(tbl.Shards) > 0 {
				return
			}
			if tbl != nil && countEligibleNodes(tbl) >= expect && initHasNodesForCounts(tbl, rf, s.cfg.ShardCount, s.cfg.IdemShardCount, s.cfg.KVShardCount, s.cfg.QueueShardCount) {
				cmd := cluster.Command{
					Type:             cluster.CmdInit,
					RF:               rf,
					NumRunShards:     s.cfg.ShardCount,
					NumIdemShards:    s.cfg.IdemShardCount,
					NumKVShards:      s.cfg.KVShardCount,
					NumQueueShards:   s.cfg.QueueShardCount,
					MinFormatVersion: cluster.MinSupportedFormatVersion,
				}
				if s.cfg.LeaseTTL > 0 {
					cmd.LeaseTTLMS = s.cfg.LeaseTTL.Milliseconds()
				}
				if s.cfg.MaxDrift > 0 {
					cmd.MaxDriftMS = s.cfg.MaxDrift.Milliseconds()
				}
				_, err := s.coord.Propose(ctx, cmd)
				if err == nil || errors.Is(err, cluster.ErrAlreadyExists) {
					return
				}
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func nodeRegistered(tbl *cluster.Table, nodeID string) bool {
	row, ok := tbl.Node(nodeID)
	return ok && !row.Removed
}

func countEligibleNodes(tbl *cluster.Table) int {
	count := 0
	for _, n := range tbl.LiveNodes() {
		if !n.Degraded && !n.Drain {
			count++
		}
	}
	return count
}

// initHasNodes reports whether each shard kind that CmdInit creates has rf
// eligible nodes that accept it when run shards are included.
func initHasNodes(tbl *cluster.Table, rf, idemShards, kvShards int) bool {
	return initHasNodesForCounts(tbl, rf, 1, idemShards, kvShards, 0)
}

// initHasNodesForCounts reports whether each shard kind that CmdInit creates
// has rf eligible nodes that accept it. The table refuses CmdInit when it does
// not, and each refused CmdInit is one more entry in the Raft log.
func initHasNodesForCounts(tbl *cluster.Table, rf, runShards, idemShards, kvShards, queueShards int) bool {
	if runShards <= 0 && idemShards <= 0 && kvShards <= 0 && queueShards <= 0 {
		return false
	}
	var run, idem, kv, queue int
	for _, n := range tbl.LiveNodes() {
		if n.Degraded || n.Drain {
			continue
		}
		if n.ShardKinds.Accepts(cluster.ShardKindRun) {
			run++
		}
		if n.ShardKinds.Accepts(cluster.ShardKindIdem) {
			idem++
		}
		if n.ShardKinds.Accepts(cluster.ShardKindKV) {
			kv++
		}
		if n.ShardKinds.Accepts(cluster.ShardKindQueue) {
			queue++
		}
	}
	return (runShards <= 0 || run >= rf) &&
		(idemShards <= 0 || idem >= rf) &&
		(kvShards <= 0 || kv >= rf) &&
		(queueShards <= 0 || queue >= rf)
}

func (s *Store) runLoop(ctx context.Context) error {
	tick := time.NewTicker(defaultRunPollPeriod)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			if s.isRemoved() {
				return ErrRemoved
			}
		}
	}
}

func (s *Store) isRemoved() bool {
	if s.coord == nil {
		return false
	}
	tbl := s.coord.Table()
	if tbl == nil {
		return false
	}
	row, ok := tbl.Node(s.cfg.NodeID)
	return ok && row.Removed
}

// WaitReady blocks until the node passes all readiness checks or ctx is
// cancelled. Start must be called before WaitReady.
func (s *Store) WaitReady(ctx context.Context) error {
	select {
	case <-s.started:
	case <-ctx.Done():
		return ctx.Err()
	}

	if st := s.ReadyStatus(); st.Status == statusReady {
		return nil
	}

	tick := time.NewTicker(readyPollPeriod)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			st := s.ReadyStatus()
			return fmt.Errorf("clusterfx: store not ready (%s): %w", st.Reason, ctx.Err())
		case <-tick.C:
			if st := s.ReadyStatus(); st.Status == statusReady {
				return nil
			}
		}
	}
}

// CutDrain aborts any in-flight graceful drain immediately.
func (s *Store) CutDrain() {
	s.cutOnce.Do(func() { close(s.cut) })
}

func (s *Store) drainCut() bool {
	select {
	case <-s.cut:
		return true
	default:
		return false
	}
}

// Stop gracefully drains primary shard ownership to in-sync followers (unless
// SkipDrain is set or CutDrain was called) and closes all listeners, engines,
// WAL, and coordinator resources.
func (s *Store) Stop(ctx context.Context) error {
	var stopErr error
	s.stopOnce.Do(func() {
		s.draining.Store(true)
		if !s.cfg.SkipDrain && !s.drainCut() && s.startedFlag.Load() && !s.closed.Load() {
			stopErr = s.drainPrimaries(ctx)
		}
		if closeErr := s.closeAll(); closeErr != nil {
			stopErr = errors.Join(stopErr, closeErr)
		}
	})
	return stopErr
}

// drainPrimaries transfers leadership of every locally owned primary shard
// that has another in-sync replica before the node shuts down.
func (s *Store) drainPrimaries(ctx context.Context) error {
	if s.node == nil || s.coord == nil {
		return nil
	}
	tbl := s.coord.Table()
	if tbl == nil || len(tbl.Shards) == 0 {
		return nil
	}

	drainCtx, cancel := context.WithTimeout(ctx, s.cfg.DrainTimeout)
	defer cancel()
	stopCut := make(chan struct{})
	defer close(stopCut)
	go func() {
		select {
		case <-s.cut:
			cancel()
		case <-stopCut:
		case <-drainCtx.Done():
		}
	}()

	started := time.Now()
	var transferErrs []error
	for _, initial := range tbl.ShardsForNode(s.cfg.NodeID) {
		sr := initial
		if latest := s.coord.Table(); latest != nil {
			if cur, ok := latest.Shard(initial.ShardID); ok {
				sr = cur
			}
		}
		if sr.Primary != s.cfg.NodeID {
			continue
		}
		targets := transferTargets(sr, s.cfg.NodeID)
		if len(targets) == 0 {
			continue
		}
		var lastErr error
		transferred := false
		for _, target := range targets {
			err := s.node.SendTransferPrimary(drainCtx, s.cfg.NodeID, sr.ShardID, target, sr.Term)
			if err == nil || errors.Is(err, cluster.ErrNotPrimary) || errors.Is(err, cluster.ErrTermStale) {
				transferred = true
				break
			}
			lastErr = fmt.Errorf("shard %d -> %s: %w", sr.ShardID, target, err)
		}
		if !transferred && lastErr != nil {
			transferErrs = append(transferErrs, lastErr)
		}
	}

	err := errors.Join(transferErrs...)
	s.logr.Info("state store node drained",
		"node_id", s.cfg.NodeID,
		"duration", time.Since(started),
		"err", err,
	)
	return err
}

func transferTargets(sr cluster.ShardRow, selfID string) []string {
	candidates := make([]string, 0, len(sr.InSync))
	for _, id := range sr.InSync {
		if id != "" && id != selfID {
			candidates = append(candidates, id)
		}
	}
	slices.Sort(candidates)
	return candidates
}

// closeAll tears down every started component in dependency order:
// background loops -> controller -> HTTP server -> TCP transport -> storage
// node -> coordinator.
func (s *Store) closeAll() error {
	s.closed.Store(true)

	if s.runCancel != nil {
		s.runCancel()
	}
	s.bgWG.Wait()

	if s.ctrl != nil {
		s.ctrl.Stop()
	}

	var errs []error
	if s.healthSrv != nil {
		if err := s.healthSrv.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, err)
		}
		if s.healthDone != nil {
			<-s.healthDone
		}
	}
	if s.tr != nil {
		if err := s.tr.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.node != nil {
		if err := s.node.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.coord != nil {
		if err := s.coord.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

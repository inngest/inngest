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
	"log/slog"
	"math"
	"net"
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
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/service/servicefx"
	"go.uber.org/fx"
)

// Supported values for ObservabilityConfig.Metrics.
const (
	MetricsNone       = "none"
	MetricsPrometheus = "prometheus"
	MetricsOTLP       = "otlp"
)

// DefaultCatchupBandwidthBytesPerSec limits the snapshot downloads that
// share a follower's network connection.
const DefaultCatchupBandwidthBytesPerSec int64 = 256 << 20

// DefaultCatchupFlushBytesPerSec limits each run snapshot flush on the
// primary so it leaves disk bandwidth for writes.
const DefaultCatchupFlushBytesPerSec int64 = 128 << 20

// DefaultServerWALDelay is the default WAL group-commit linger delay (1ms) used
// by production server entrypoints (e.g. `statestore node --wal-delay`).
// On RF>=2 primaries, lingering up to 1ms (or flushing early once pending
// records hit wal.DefaultMaxBatchBytes = 512 KiB) coalesces concurrent
// multi-shard writes into far fewer Fdatasync calls and larger LZ4 batches,
// raising sustained write throughput from NVMe fsync limits (~2-5k IOPS) to
// 50k+ RPS while capping added tail latency at <= 1ms. Followers flush
// replicated batches immediately via AppendBatchStaged(..., true) so they do
// not add a second linger delay on the replication critical path, and RF=1
// primaries force auto-sync regardless of WALDelay so single-replica writes
// remain immediately durable. Zero-value TuningConfig.WALDelay stays 0 in
// library callers so embedded and deterministic SimClock tests keep immediate
// per-batch Fdatasync.
// Higher: fewer Fdatasync calls and better batch compression under extreme
// concurrency, at the cost of higher low-QPS write latency and more pending WAL
// bytes buffered in memory.
// Lower (0 = immediate Fdatasync): lowest single-write latency at low QPS, at
// the cost of hitting the disk Fdatasync IOPS ceiling under high write rates.
const DefaultServerWALDelay = 1 * time.Millisecond

const (
	defaultDrainTimeout           = 30 * time.Second
	defaultDrainConcurrency       = 16
	drainTransferInProgressPoll   = 25 * time.Millisecond
	raftTransferLeadershipTimeout = 5 * time.Second
	bootstrapPollPeriod           = 50 * time.Millisecond
	readyPollPeriod               = 15 * time.Millisecond
	defaultRunPollPeriod          = 250 * time.Millisecond
	// queueBulkHandlerHeadroom reserves 512 bulk transport handler slots above
	// ClaimWorkLimit so parked ClaimWork long-polls cannot starve snapshots,
	// catchup chunks, or KV/queue bulk reads (total >= ClaimWorkLimit + 512).
	queueBulkHandlerHeadroom = 512

	// Mixed 4-engine baseline Pebble cache budgets for joining nodes whose shard
	// counts are not known at startup (25% Run + 15% Queue + 5% Finalize + 8% KV
	// + 4% Idem = 57% < 65% off-heap ceiling, leaving >= 8% for RunIndex). On
	// dedicated or partial-role nodes, cluster.NodeOffHeapBudgetRatios scales
	// these shares up proportionally and caps each cache at
	// pct * pebbleCacheMaxBytesPerPercent (1 GiB per percentage point, matching
	// 8 GiB at 8% and 4 GiB at 4% on mixed nodes while allowing up to 50 GiB on
	// dedicated KV-only or Idem-only hosts).
	pebbleCacheMaxBytesPerPercent int64 = 1 << 30
	joiningKVCachePercent               = 8
	maxJoiningKVCacheBytes        int64 = joiningKVCachePercent * pebbleCacheMaxBytesPerPercent
	joiningIdemCachePercent             = 4
	maxJoiningIdemCacheBytes      int64 = joiningIdemCachePercent * pebbleCacheMaxBytesPerPercent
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

// SecurityConfig configures transport authentication, TLS, and network binding
// restrictions for cluster RPC, embedded Raft, and HTTP endpoints.
type SecurityConfig struct {
	AuthToken          string
	AcceptedAuthTokens []string
	// DebugAuthToken optionally secures /debug/* HTTP endpoints with a
	// dedicated secret distinct from the cluster RPC AuthToken.
	DebugAuthToken string
	TLSConfig      *tls.Config
	ServerTLS      *tls.Config
	ClientTLS      *tls.Config
	RaftServerTLS  *tls.Config
	RaftClientTLS  *tls.Config
	// HTTPServerTLS optionally enables TLS 1.3 on the HTTPServer serving
	// /health, /ready, /metrics, and /debug/*.
	HTTPServerTLS *tls.Config
	LoopbackOnly  bool
}

// ObservabilityConfig configures HTTP debug endpoints, profiling, metrics, and
// Top-K traffic sampling.
type ObservabilityConfig struct {
	// DisableDebugHTTP disables registering the JSON /debug/* inspection
	// endpoints on HTTPAddr (/health, /ready, and /metrics remain unaffected).
	DisableDebugHTTP bool
	// Pprof enables /debug/pprof endpoints on HTTPAddr.
	Pprof bool
	// Metrics controls metrics exposition (MetricsNone, MetricsPrometheus, or
	// MetricsOTLP). Empty defaults to MetricsPrometheus.
	Metrics string
	// MetricsInterval controls periodic store and coordinator metrics export.
	MetricsInterval time.Duration
	// TopKSampleRate controls rolling Top-K traffic sampling (0 uses default).
	TopKSampleRate int64
}

// AdmissionConfig configures shared WAL pending-byte, disk-headroom, and
// node-wide memory planning / admission controls.
type AdmissionConfig struct {
	// WALMaxPendingBytes caps buffered, unflushed shared WAL bytes before
	// primary writes reject with OverloadWALPending. Zero defaults to
	// cluster.DefaultWALMaxPendingBytes (64 MiB); negative disables the cap.
	WALMaxPendingBytes int64
	// Disk admission defaults to ON (MinFreeDiskBytes = max(2 GiB,
	// 2*WALSegmentBytes), 90% reject / 85% recover, 500ms probe interval)
	// unless DisableDiskAdmission is set.
	DisableDiskAdmission bool
	MinFreeDiskBytes     uint64
	DiskRejectUsedPct    int
	DiskRecoverUsedPct   int
	DiskProbeInterval    time.Duration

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
	// DisableDynamicGoMemLimit keeps the startup limit for the life of the process.
	DisableDynamicGoMemLimit bool
}

// TuningConfig holds engine sizing, replication, WAL, catchup, lifecycle, and
// discovery tuning parameters forwarded to the underlying node, controller, and
// Raft coordinator. Zero values use package defaults unless noted otherwise.
type TuningConfig struct {
	// Engine sizing and maintenance tuning.
	RunMaxRuns                      int
	RunIndexSprigs                  int
	RunArenaBytes                   int
	RunFlushAge                     time.Duration
	RunHighWaterMark                float64
	RunMaintInterval                time.Duration
	RunIndexBudgetBytes             int64
	PebbleMaxConcurrentCompactions  int
	PebbleTargetByteDeletionRate    int
	IdemPebbleCacheBytes            int64
	KVPebblePoolDBs                 int
	KVCacheBytes                    int64
	KVMemTableBytes                 int
	KVUseMemEngine                  bool
	QueueColdIndexMemTableBytes     int
	QueueUseMemColdIndex            bool
	QueueUseMemCold                 bool
	QueueV2                         bool
	QueuePebblePoolDBs              int
	QueueDirectColdLeadMS           int64
	QueueMaxSegmentsPerSST          int
	QueueMaxSSTDueSpanMS            int64
	QueueColdLogSegmentBytes        int64
	QueueColdLogSealIdleAge         time.Duration
	QueueReadPoolMaxBytes           int64
	QueueReadPoolMaxTenantBytes     int64
	QueueArenaMaxBytes              int64
	QueueReadyHubMaxEntries         int
	QueueReadyHubMaxEntriesPerScope int
	QueueReadyHubMaxEntriesPerL1    int
	ClaimWorkLimit                  int

	// Replication, WAL, catchup, lifecycle, and discovery tuning.
	ReportInterval          time.Duration
	AckTimeout              time.Duration
	TimeoutEvictAfter       time.Duration
	DrainTimeout            time.Duration
	LeaseTTL                time.Duration
	MaxDrift                time.Duration
	StepInterval            time.Duration
	WALSegmentBytes         int64
	WALStripes              int
	WALDelay                time.Duration
	StuckFenceEscalateBytes int64
	StuckFenceEscalateAfter time.Duration
	DisableLZ4WAL           bool
	MaxConcurrentCatchups   int
	// CatchupFlushBytesPerSec limits each run snapshot flush on the primary.
	// zero uses DefaultCatchupFlushBytesPerSec.  negative disables the limit.
	CatchupFlushBytesPerSec int64
	// CatchupBandwidthBytesPerSec limits snapshot downloads across both catchup
	// pools.  zero uses DefaultCatchupBandwidthBytesPerSec.  negative disables the limit.
	CatchupBandwidthBytesPerSec int64
	MountConcurrency            int
	ReplMaxInFlightBatches      int
	ReplMaxInFlightBulkBatches  int
	ReplMaxInFlightBytes        int
	ReplMaxBulkBatchBytes       int
	DiscoveryInterval           time.Duration
	DiscoveryTimeout            time.Duration
	DNSResolver                 clusternet.DNSResolver
	// VoterReplaceAfter is how long a non-leader Raft voter must remain dead or
	// draining before the Raft leader automatically replaces it (0 defaults to
	// 5 minutes).
	VoterReplaceAfter time.Duration
	// DisableAutoVoterReplace disables leader-driven automatic dead-voter
	// replacement and 2-voter quorum recovery.
	DisableAutoVoterReplace bool
	InMemoryRaft            bool
	EngineOpts              []engine.Option
	TuneRaft                func(*raft.Config)
	SkipDrain               bool
}

// Config configures one State Store cluster node.
type Config struct {
	// NodeID uniquely identifies this node in the routing table and Raft
	// cluster. Required.
	NodeID string
	// AZ is the availability zone advertised for this node.
	AZ string
	// BootID uniquely identifies this process incarnation. When empty,
	// cluster.Node generates a monotonic boot identifier.
	BootID string
	// ShardKinds is the set of shard kinds that this node accepts replicas
	// of. The zero value accepts every kind.
	ShardKinds cluster.ShardKindSet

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
	// RaftAdvertiseAddr is the routable Raft TCP address advertised to peers.
	// Defaults to RaftAddr when empty.
	RaftAdvertiseAddr string
	// HTTPAddr is the TCP address for the HTTP server serving /health, /ready,
	// /metrics, JSON /debug/* inspection endpoints, and optional /debug/pprof.
	// Empty disables the HTTP server.
	HTTPAddr string

	// DataDir is the root directory for the node's shared WAL, per-shard cold
	// and aux files, and Raft log/snapshot state. Required.
	DataDir string
	// WALDir optionally overrides the shared WAL directory (defaults to
	// filepath.Join(DataDir, "wal")).
	WALDir string

	// Seeds lists cluster RPC addresses of voter nodes (static IP:port, DNS
	// A/AAAA host:port, or DNS SRV names) used by non-voter storage nodes (via
	// cluster.RemoteCoordinator).
	Seeds []string
	// Join lists seed addresses (static IP:port, DNS A/AAAA host:port, or DNS
	// SRV names) used by Raft voter nodes for automatic peer discovery and
	// cluster joining.
	Join []string
	// Peers lists the static Raft bootstrap membership for voter nodes. When
	// empty on a voter node with NoBootstrap == false and Join empty, the node
	// bootstraps a single-voter cluster containing itself.
	Peers []PeerConfig
	// NoBootstrap skips Raft bootstrap on startup so the node can be added to
	// an existing Raft cluster as a learner/voter.
	NoBootstrap bool
	// BootstrapExpect is the number of live registered nodes the Raft leader
	// waits for before proposing CmdInit. When zero and any initial shard
	// count is > 0, it defaults to max(1, len(Peers)).
	BootstrapExpect int
	// ReplicationFactor is the per-shard replication factor (1, 2, or 3).
	// When any initial shard count is > 0 and ReplicationFactor == 0, it
	// defaults to cluster.DefaultRF (2) if BootstrapExpect >= 2, or 1 for
	// single-node clusters.
	ReplicationFactor int

	// ShardCount is the number of run shards to initialize on cluster
	// bootstrap. At least one of ShardCount, IdemShardCount, KVShardCount, or
	// QueueShardCount must be > 0 on a bootstrap node (when NoBootstrap is
	// false and Join and Seeds are empty).
	ShardCount int
	// IdemShardCount is the number of idempotency shards to initialize on
	// cluster bootstrap.
	IdemShardCount int
	// KVShardCount is the number of KV shards to initialize on cluster
	// bootstrap. Zero disables KV shards.
	KVShardCount int
	// QueueShardCount is the number of queue shards to initialize on cluster
	// bootstrap. Zero disables queue shards.
	QueueShardCount int
	// QueuePartitionCount is the number of logical Queue partitions to
	// initialize on cluster bootstrap. Zero uses the table default (one
	// fallback partition per group); when > 0, must be >= QueueShardCount and
	// <= cluster.SlotCount.
	QueuePartitionCount int

	// KeyTTL is the retention TTL for idempotency keys and tombstones across
	// all mounted shards. Required (> 0).
	KeyTTL time.Duration

	Security      SecurityConfig
	Observability ObservabilityConfig
	Admission     AdmissionConfig
	Tuning        TuningConfig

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
	if c.Tuning.RunMaxRuns < 0 {
		return fmt.Errorf("clusterfx: RunMaxRuns must be >= 0 (got %d): %w", c.Tuning.RunMaxRuns, statestore.ErrInvalidArg)
	}
	if c.Tuning.RunIndexSprigs < 0 {
		return fmt.Errorf("clusterfx: RunIndexSprigs must be >= 0 (got %d): %w", c.Tuning.RunIndexSprigs, statestore.ErrInvalidArg)
	}
	if c.Tuning.RunArenaBytes < 0 {
		return fmt.Errorf("clusterfx: RunArenaBytes must be >= 0 (got %d): %w", c.Tuning.RunArenaBytes, statestore.ErrInvalidArg)
	}
	if c.Tuning.RunFlushAge < 0 {
		return fmt.Errorf("clusterfx: RunFlushAge must be >= 0 (got %v): %w", c.Tuning.RunFlushAge, statestore.ErrInvalidArg)
	}
	if math.IsNaN(c.Tuning.RunHighWaterMark) || c.Tuning.RunHighWaterMark < 0 || c.Tuning.RunHighWaterMark > 1 {
		return fmt.Errorf("clusterfx: RunHighWaterMark must be in [0, 1] (got %v): %w", c.Tuning.RunHighWaterMark, statestore.ErrInvalidArg)
	}
	if c.Tuning.RunIndexBudgetBytes < 0 {
		return fmt.Errorf("clusterfx: RunIndexBudgetBytes must be >= 0 (got %d): %w", c.Tuning.RunIndexBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.Admission.NodeMemoryTotalBytes < 0 {
		return fmt.Errorf("clusterfx: NodeMemoryTotalBytes must be >= 0 (got %d): %w", c.Admission.NodeMemoryTotalBytes, statestore.ErrInvalidArg)
	}
	if c.Admission.NodeRunArenaBudgetBytes < 0 {
		return fmt.Errorf("clusterfx: NodeRunArenaBudgetBytes must be >= 0 (got %d): %w", c.Admission.NodeRunArenaBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.Admission.NodeQueueArenaBudgetBytes < 0 {
		return fmt.Errorf("clusterfx: NodeQueueArenaBudgetBytes must be >= 0 (got %d): %w", c.Admission.NodeQueueArenaBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.Admission.NodeTailBudgetBytes < 0 {
		return fmt.Errorf("clusterfx: NodeTailBudgetBytes must be >= 0 (got %d): %w", c.Admission.NodeTailBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.Admission.NodeStagingBudgetBytes < 0 {
		return fmt.Errorf("clusterfx: NodeStagingBudgetBytes must be >= 0 (got %d): %w", c.Admission.NodeStagingBudgetBytes, statestore.ErrInvalidArg)
	}
	if c.Tuning.QueueReadyHubMaxEntries < 0 {
		return fmt.Errorf("clusterfx: QueueReadyHubMaxEntries must be >= 0 (got %d): %w", c.Tuning.QueueReadyHubMaxEntries, statestore.ErrInvalidArg)
	}
	if c.Tuning.QueueReadyHubMaxEntriesPerScope < 0 {
		return fmt.Errorf("clusterfx: QueueReadyHubMaxEntriesPerScope must be >= 0 (got %d): %w", c.Tuning.QueueReadyHubMaxEntriesPerScope, statestore.ErrInvalidArg)
	}
	if c.Tuning.QueueReadyHubMaxEntriesPerL1 < 0 {
		return fmt.Errorf("clusterfx: QueueReadyHubMaxEntriesPerL1 must be >= 0 (got %d): %w", c.Tuning.QueueReadyHubMaxEntriesPerL1, statestore.ErrInvalidArg)
	}
	if c.Admission.DiskRejectUsedPct < 0 || c.Admission.DiskRejectUsedPct == 1 || c.Admission.DiskRejectUsedPct >= 100 {
		return fmt.Errorf("clusterfx: DiskRejectUsedPct must be 0 or in [2, 99] (got %d): %w", c.Admission.DiskRejectUsedPct, statestore.ErrInvalidArg)
	}
	if c.Admission.DiskRecoverUsedPct < 0 || c.Admission.DiskRecoverUsedPct >= 100 {
		return fmt.Errorf("clusterfx: DiskRecoverUsedPct must be in [0, 99] (got %d): %w", c.Admission.DiskRecoverUsedPct, statestore.ErrInvalidArg)
	}
	effRejectPct := c.Admission.DiskRejectUsedPct
	if effRejectPct == 0 {
		effRejectPct = cluster.DefaultDiskRejectUsedPct
	}
	if c.Admission.DiskRecoverUsedPct > 0 && c.Admission.DiskRecoverUsedPct >= effRejectPct {
		return fmt.Errorf("clusterfx: DiskRecoverUsedPct (%d) must be < DiskRejectUsedPct (%d): %w", c.Admission.DiskRecoverUsedPct, effRejectPct, statestore.ErrInvalidArg)
	}
	if c.Admission.DiskProbeInterval < 0 {
		return fmt.Errorf("clusterfx: DiskProbeInterval must be >= 0 (got %v): %w", c.Admission.DiskProbeInterval, statestore.ErrInvalidArg)
	}
	switch c.Observability.Metrics {
	case "", MetricsNone, MetricsPrometheus, MetricsOTLP:
	default:
		return fmt.Errorf("clusterfx: metrics must be %q, %q, or %q, got %q", MetricsNone, MetricsPrometheus, MetricsOTLP, c.Observability.Metrics)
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
	if c.Tuning.PebbleMaxConcurrentCompactions < 0 {
		return fmt.Errorf("clusterfx: PebbleMaxConcurrentCompactions must be >= 0 (got %d): %w", c.Tuning.PebbleMaxConcurrentCompactions, statestore.ErrInvalidArg)
	}
	if c.Tuning.PebbleTargetByteDeletionRate < 0 {
		return fmt.Errorf("clusterfx: PebbleTargetByteDeletionRate must be >= 0 (got %d): %w", c.Tuning.PebbleTargetByteDeletionRate, statestore.ErrInvalidArg)
	}
	if c.Tuning.IdemPebbleCacheBytes < 0 {
		return fmt.Errorf("clusterfx: IdemPebbleCacheBytes must be >= 0 (got %d): %w", c.Tuning.IdemPebbleCacheBytes, statestore.ErrInvalidArg)
	}
	if c.ShardCount > 0 && c.IdemShardCount == 0 {
		return fmt.Errorf("clusterfx: Run shards (ShardCount=%d) require IdemShardCount > 0: %w", c.ShardCount, statestore.ErrInvalidArg)
	}
	if c.KVShardCount < 0 {
		return fmt.Errorf("clusterfx: KVShardCount must be >= 0, got %d", c.KVShardCount)
	}
	if c.Tuning.KVPebblePoolDBs < 0 || c.Tuning.KVPebblePoolDBs > pebblepool.MaxNumDBs {
		return fmt.Errorf("clusterfx: KVPebblePoolDBs must be in [0, %d] (got %d): %w", pebblepool.MaxNumDBs, c.Tuning.KVPebblePoolDBs, statestore.ErrInvalidArg)
	}
	if c.Tuning.KVCacheBytes < 0 {
		return fmt.Errorf("clusterfx: KVCacheBytes must be >= 0, got %d", c.Tuning.KVCacheBytes)
	}
	if c.Tuning.ReplMaxInFlightBatches < 0 {
		return fmt.Errorf("clusterfx: ReplMaxInFlightBatches must be >= 0, got %d", c.Tuning.ReplMaxInFlightBatches)
	}
	if c.Tuning.ReplMaxInFlightBulkBatches < 0 {
		return fmt.Errorf("clusterfx: ReplMaxInFlightBulkBatches must be >= 0, got %d", c.Tuning.ReplMaxInFlightBulkBatches)
	}
	if c.Tuning.ReplMaxInFlightBytes < 0 {
		return fmt.Errorf("clusterfx: ReplMaxInFlightBytes must be >= 0, got %d", c.Tuning.ReplMaxInFlightBytes)
	}
	if c.Tuning.ReplMaxBulkBatchBytes < 0 {
		return fmt.Errorf("clusterfx: ReplMaxBulkBatchBytes must be >= 0, got %d", c.Tuning.ReplMaxBulkBatchBytes)
	}
	if err := cluster.ValidateKVMemTableBytes(c.Tuning.KVMemTableBytes); err != nil {
		return fmt.Errorf("clusterfx: %w", err)
	}
	if c.QueueShardCount < 0 {
		return fmt.Errorf("clusterfx: QueueShardCount must be >= 0, got %d", c.QueueShardCount)
	}
	if c.QueuePartitionCount < 0 {
		return fmt.Errorf("clusterfx: QueuePartitionCount must be >= 0 (got %d): %w", c.QueuePartitionCount, statestore.ErrInvalidArg)
	}
	if c.QueuePartitionCount > cluster.SlotCount {
		return fmt.Errorf("clusterfx: QueuePartitionCount %d exceeds maximum %d: %w", c.QueuePartitionCount, cluster.SlotCount, statestore.ErrInvalidArg)
	}
	if c.QueuePartitionCount > 0 && c.QueuePartitionCount < c.QueueShardCount {
		return fmt.Errorf("clusterfx: QueuePartitionCount (%d) must be >= QueueShardCount (%d): %w",
			c.QueuePartitionCount, c.QueueShardCount, statestore.ErrInvalidArg)
	}
	if err := cluster.ValidateQueueColdIndexMemTableBytes(c.Tuning.QueueColdIndexMemTableBytes); err != nil {
		return fmt.Errorf("clusterfx: %w", err)
	}
	if err := (cluster.NodeConfig{
		QueueV2:                     c.Tuning.QueueV2,
		QueuePebblePoolDBs:          c.Tuning.QueuePebblePoolDBs,
		QueueDirectColdLeadMS:       c.Tuning.QueueDirectColdLeadMS,
		QueueMaxSegmentsPerSST:      c.Tuning.QueueMaxSegmentsPerSST,
		QueueMaxSSTDueSpanMS:        c.Tuning.QueueMaxSSTDueSpanMS,
		QueueColdLogSegmentBytes:    c.Tuning.QueueColdLogSegmentBytes,
		QueueColdLogSealIdleAge:     c.Tuning.QueueColdLogSealIdleAge,
		QueueReadPoolMaxBytes:       c.Tuning.QueueReadPoolMaxBytes,
		QueueReadPoolMaxTenantBytes: c.Tuning.QueueReadPoolMaxTenantBytes,
	}).ValidateQueueV2Config(); err != nil {
		return fmt.Errorf("clusterfx: %w", err)
	}
	if c.Tuning.ClaimWorkLimit < 0 {
		return fmt.Errorf("clusterfx: ClaimWorkLimit must be >= 0, got %d", c.Tuning.ClaimWorkLimit)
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
	if c.ShardKinds.Accepts(cluster.ShardKindIdem) && (c.IdemShardCount > 0 || c.Tuning.IdemPebbleCacheBytes > 0) {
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
		opts := make([]engine.Option, 0, len(c.Tuning.EngineOpts)+4)
		opts = append(opts, c.Tuning.EngineOpts...)
		if effectiveBudget > 0 {
			opts = append(opts, engine.WithRunIndexBudget(engine.NewRunIndexBudget(effectiveBudget)))
		}
		if c.Tuning.RunMaxRuns > 0 {
			opts = append(opts, engine.WithMaxRuns(c.Tuning.RunMaxRuns))
		}
		if c.Tuning.RunIndexSprigs > 0 {
			opts = append(opts, engine.WithNumSprigs(c.Tuning.RunIndexSprigs))
		}
		if c.Tuning.RunArenaBytes > 0 {
			opts = append(opts, engine.WithArenaBytes(c.Tuning.RunArenaBytes))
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
		if c.Tuning.RunMaxRuns > 0 || c.Tuning.RunIndexSprigs > 0 {
			if _, err := engine.EstimateRunIndexBytes(c.Tuning.RunMaxRuns, c.Tuning.RunIndexSprigs); err != nil {
				return fmt.Errorf("clusterfx: invalid run index sizing: %v: %w", err, statestore.ErrInvalidArg)
			}
		}
		if c.Tuning.RunArenaBytes > 0 {
			if err := engine.ValidateArenaBytes(c.Tuning.RunArenaBytes); err != nil {
				return fmt.Errorf("clusterfx: %w", err)
			}
		}
	}
	var kvDBs, queueReplicas int
	if (c.KVShardCount > 0 || !c.hasBootstrapShards()) && !c.Tuning.KVUseMemEngine && c.ShardKinds.Accepts(cluster.ShardKindKV) {
		kvDBs = c.effectiveKVPebblePoolDBs()
	}
	if c.Tuning.QueueV2 {
		if (c.QueueShardCount > 0 || !c.hasBootstrapShards()) && !c.Tuning.QueueUseMemColdIndex && c.ShardKinds.Accepts(cluster.ShardKindQueue) {
			queueReplicas = c.effectiveQueuePebblePoolDBs()
		}
	} else if c.QueueShardCount > 0 && !c.Tuning.QueueUseMemColdIndex && c.ShardKinds.Accepts(cluster.ShardKindQueue) {
		queueReplicas = c.estimateQueueReplicasPerNode()
	}
	if kvDBs > 0 || queueReplicas > 0 {
		cacheBytes, err := c.resolvedKVCacheBytes()
		if err != nil {
			return fmt.Errorf("clusterfx: %w", err)
		}
		kvMemTableBytes := c.Tuning.KVMemTableBytes
		if kvMemTableBytes == 0 {
			kvMemTableBytes = cluster.DefaultKVMemTableBytes
		}
		queueMemTableBytes := c.Tuning.QueueColdIndexMemTableBytes
		if queueMemTableBytes == 0 {
			queueMemTableBytes = cluster.DefaultQueueColdIndexMemTableBytes
		}
		if err := cluster.ValidateSharedPebbleCacheBudget(
			cacheBytes,
			cluster.DefaultMinKVBlockCacheBytes,
			kvDBs,
			int64(kvMemTableBytes),
			queueReplicas,
			int64(queueMemTableBytes),
		); err != nil {
			return fmt.Errorf("clusterfx: %w", err)
		}
	}
	if c.Tuning.ReportInterval < 0 {
		return fmt.Errorf("clusterfx: ReportInterval must be >= 0, got %v", c.Tuning.ReportInterval)
	}
	if c.Tuning.AckTimeout < 0 {
		return fmt.Errorf("clusterfx: AckTimeout must be >= 0, got %v", c.Tuning.AckTimeout)
	}
	if c.Tuning.TimeoutEvictAfter < 0 {
		return fmt.Errorf("clusterfx: TimeoutEvictAfter must be >= 0, got %v", c.Tuning.TimeoutEvictAfter)
	}
	if c.Tuning.DrainTimeout < 0 {
		return fmt.Errorf("clusterfx: DrainTimeout must be >= 0, got %v", c.Tuning.DrainTimeout)
	}
	if c.Tuning.LeaseTTL < 0 {
		return fmt.Errorf("clusterfx: LeaseTTL must be >= 0, got %v", c.Tuning.LeaseTTL)
	}
	if c.Tuning.MaxDrift < 0 {
		return fmt.Errorf("clusterfx: MaxDrift must be >= 0, got %v", c.Tuning.MaxDrift)
	}
	if c.Tuning.StepInterval < 0 {
		return fmt.Errorf("clusterfx: StepInterval must be >= 0, got %v", c.Tuning.StepInterval)
	}
	if c.Tuning.DiscoveryInterval < 0 {
		return fmt.Errorf("clusterfx: DiscoveryInterval must be >= 0, got %v", c.Tuning.DiscoveryInterval)
	}
	if c.Tuning.DiscoveryTimeout < 0 {
		return fmt.Errorf("clusterfx: DiscoveryTimeout must be >= 0, got %v", c.Tuning.DiscoveryTimeout)
	}
	if c.Tuning.VoterReplaceAfter < 0 {
		return fmt.Errorf("clusterfx: VoterReplaceAfter must be >= 0 (got %v): %w", c.Tuning.VoterReplaceAfter, statestore.ErrInvalidArg)
	}
	if c.Observability.MetricsInterval < 0 {
		return fmt.Errorf("clusterfx: MetricsInterval must be >= 0, got %v", c.Observability.MetricsInterval)
	}
	if c.Tuning.WALSegmentBytes < 0 {
		return fmt.Errorf("clusterfx: WALSegmentBytes must be >= 0, got %d", c.Tuning.WALSegmentBytes)
	}
	if c.Tuning.WALStripes < 0 || c.Tuning.WALStripes > cluster.MaxWALStripes {
		return fmt.Errorf("clusterfx: WALStripes must be between 0 and %d, got %d", cluster.MaxWALStripes, c.Tuning.WALStripes)
	}
	if c.Tuning.WALDelay < 0 {
		return fmt.Errorf("clusterfx: WALDelay must be >= 0, got %s", c.Tuning.WALDelay)
	}
	if c.Observability.TopKSampleRate < 0 {
		return fmt.Errorf("clusterfx: TopKSampleRate must be >= 0, got %d", c.Observability.TopKSampleRate)
	}
	if c.Tuning.MaxConcurrentCatchups < 0 {
		return fmt.Errorf("clusterfx: MaxConcurrentCatchups must be >= 0 (got %d): %w", c.Tuning.MaxConcurrentCatchups, statestore.ErrInvalidArg)
	}
	if c.Tuning.MountConcurrency < 0 {
		return fmt.Errorf("clusterfx: MountConcurrency must be >= 0 (got %d): %w", c.Tuning.MountConcurrency, statestore.ErrInvalidArg)
	}
	if c.Security.LoopbackOnly {
		if !tcp.IsLoopbackAddr(c.BindAddr) {
			return fmt.Errorf("clusterfx: %w: BindAddr %q", tcp.ErrLoopbackOnly, c.BindAddr)
		}
		if c.AdvertiseAddr != "" && !tcp.IsLoopbackAddr(c.AdvertiseAddr) {
			return fmt.Errorf("clusterfx: %w: AdvertiseAddr %q", tcp.ErrLoopbackOnly, c.AdvertiseAddr)
		}
		if c.RaftAddr != "" && !tcp.IsLoopbackAddr(c.RaftAddr) {
			return fmt.Errorf("clusterfx: %w: RaftAddr %q", tcp.ErrLoopbackOnly, c.RaftAddr)
		}
		if c.RaftAdvertiseAddr != "" && !tcp.IsLoopbackAddr(c.RaftAdvertiseAddr) {
			return fmt.Errorf("clusterfx: %w: RaftAdvertiseAddr %q", tcp.ErrLoopbackOnly, c.RaftAdvertiseAddr)
		}
		if c.HTTPAddr != "" && !tcp.IsLoopbackAddr(c.HTTPAddr) {
			return fmt.Errorf("clusterfx: %w: HTTPAddr %q", tcp.ErrLoopbackOnly, c.HTTPAddr)
		}
	}
	if c.AdvertiseAddr != "" {
		if isUnspecifiedAddr(c.AdvertiseAddr) {
			return fmt.Errorf("clusterfx: AdvertiseAddr %q must be a routable address (not unspecified): %w", c.AdvertiseAddr, statestore.ErrInvalidArg)
		}
	} else if isUnspecifiedAddr(c.BindAddr) {
		return fmt.Errorf("clusterfx: BindAddr %q is not advertisable; set AdvertiseAddr to a routable address: %w", c.BindAddr, statestore.ErrInvalidArg)
	}
	if c.Security.AuthToken == "" && len(c.Security.AcceptedAuthTokens) > 0 {
		return errors.New("clusterfx: AcceptedAuthTokens requires AuthToken")
	}
	if c.Security.DebugAuthToken != "" {
		clusterDigests := clusternet.PasswordDigests(c.Security.AuthToken, c.Security.AcceptedAuthTokens)
		if clusternet.MatchSecretDigest([]byte(c.Security.DebugAuthToken), clusterDigests) {
			return errors.New("clusterfx: DebugAuthToken must not match AuthToken or AcceptedAuthTokens")
		}
	}
	if c.RaftAddr != "" {
		raftSrv := cmp.Or(c.Security.RaftServerTLS, c.Security.ServerTLS, c.Security.TLSConfig)
		raftCli := cmp.Or(c.Security.RaftClientTLS, c.Security.ClientTLS, c.Security.TLSConfig)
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
		if p.RaftAddr == "" && (p.ID != c.NodeID || (c.RaftAddr == "" && c.RaftAdvertiseAddr == "")) {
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

func (c Config) effectiveKVPebblePoolDBs() int {
	if c.Tuning.KVPebblePoolDBs > 0 {
		return c.Tuning.KVPebblePoolDBs
	}
	return pebblepool.DefaultKVNumDBs
}

func (c Config) effectiveQueuePebblePoolDBs() int {
	if c.Tuning.QueuePebblePoolDBs > 0 {
		return c.Tuning.QueuePebblePoolDBs
	}
	return pebblepool.DefaultQueueNumDBs
}

func (c Config) estimateKVReplicasPerNode() int {
	return c.estimateReplicasPerNode(c.KVShardCount)
}

func (c Config) estimateQueueReplicasPerNode() int {
	if c.Tuning.QueueUseMemColdIndex || !c.ShardKinds.Accepts(cluster.ShardKindQueue) {
		return 0
	}
	return c.estimateReplicasPerNode(c.QueueShardCount)
}

func (c Config) isJoiningUnknownClusterSize() bool {
	return (c.RaftAddr == "" || c.NoBootstrap || len(c.Join) > 0) && c.BootstrapExpect == 0 && len(c.Peers) == 0
}

func (c Config) resolvedNodeMemoryTotalBytes() int64 {
	if c.Admission.NodeMemoryTotalBytes > 0 {
		return c.Admission.NodeMemoryTotalBytes
	}
	return cluster.DetectSystemMemoryBytes()
}

func percentOf(total, pct int64) int64 {
	if total <= 0 || pct <= 0 {
		return 0
	}
	return (total/100)*pct + ((total%100)*pct)/100
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func isUnspecifiedAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return true
	}
	if i := strings.IndexByte(host, '%'); i >= 0 {
		host = host[:i]
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		return true
	}
	return false
}

// activeShardKinds reports which shard engines are active on this node at
// startup. Joining nodes with unknown cluster size (or no bootstrap shard
// counts) derive active kinds from ShardKinds; bootstrap nodes require both
// ShardKinds acceptance and a non-zero shard count for each kind.
func (c Config) activeShardKinds() (hasRun, hasQueue, hasKV, hasIdem bool) {
	if c.isJoiningUnknownClusterSize() || !c.hasBootstrapShards() {
		return c.ShardKinds.Accepts(cluster.ShardKindRun),
			c.ShardKinds.Accepts(cluster.ShardKindQueue),
			c.ShardKinds.Accepts(cluster.ShardKindKV),
			c.ShardKinds.Accepts(cluster.ShardKindIdem)
	}
	return c.ShardCount > 0 && c.ShardKinds.Accepts(cluster.ShardKindRun),
		c.QueueShardCount > 0 && c.ShardKinds.Accepts(cluster.ShardKindQueue),
		c.KVShardCount > 0 && c.ShardKinds.Accepts(cluster.ShardKindKV),
		c.IdemShardCount > 0 && c.ShardKinds.Accepts(cluster.ShardKindIdem)
}

func (c Config) resolvedIdemPebbleCacheBytes() (int64, error) {
	if c.Tuning.IdemPebbleCacheBytes > 0 {
		return c.Tuning.IdemPebbleCacheBytes, nil
	}
	base := cluster.DefaultIdemPebbleCacheBytes
	hasRun, hasQueue, hasKV, hasIdem := c.activeShardKinds()
	if hasIdem && (c.isJoiningUnknownClusterSize() || !c.hasBootstrapShards() || c.isRoleScoped() || !hasRun) {
		if nodeTotal := c.resolvedNodeMemoryTotalBytes(); nodeTotal > 0 {
			ratios := cluster.NodeOffHeapBudgetRatiosWithEngines(
				hasRun,
				hasQueue,
				hasQueue && !c.Tuning.QueueUseMemColdIndex,
				hasKV && !c.Tuning.KVUseMemEngine,
				hasIdem,
			)
			if pct := ratios.IdemCachePercent; pct > 0 {
				base = clampInt64(
					percentOf(nodeTotal, pct),
					cluster.DefaultIdemPebbleCacheBytes,
					pct*pebbleCacheMaxBytesPerPercent,
				)
			}
		}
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
		return max(base, req), nil
	}
	return base, nil
}

func (c Config) resolvedKVCacheBytes() (int64, error) {
	if c.Tuning.KVCacheBytes > 0 {
		return c.Tuning.KVCacheBytes, nil
	}
	kvPebbleEnabled := !c.Tuning.KVUseMemEngine && c.ShardKinds.Accepts(cluster.ShardKindKV)
	queuePebbleEnabled := !c.Tuning.QueueUseMemColdIndex && c.ShardKinds.Accepts(cluster.ShardKindQueue)
	base := cluster.DefaultKVCacheBytes
	hasRun, hasQueue, hasKV, hasIdem := c.activeShardKinds()
	kvActive := hasKV && kvPebbleEnabled
	queuePebbleActive := hasQueue && queuePebbleEnabled
	if (kvActive || queuePebbleActive) && (c.isJoiningUnknownClusterSize() || !c.hasBootstrapShards() || c.isRoleScoped() || !hasRun) {
		if nodeTotal := c.resolvedNodeMemoryTotalBytes(); nodeTotal > 0 {
			ratios := cluster.NodeOffHeapBudgetRatiosWithEngines(hasRun, hasQueue, queuePebbleActive, kvActive, hasIdem)
			if pct := ratios.KVCachePercent; pct > 0 {
				minBase := cluster.DefaultKVCacheBytes
				if !kvActive || (!hasRun && !hasQueue) {
					// On Queue-ColdIndex-only nodes (!kvActive) and Pebble-only
					// nodes (!hasRun && !hasQueue), allow scaling down to the
					// minimum block cache floor (256 MiB) on small 1-4 GiB hosts
					// instead of forcing 1 GiB (50% of 2 GiB, which squeezes
					// QueueArena or fails CGO=0 GOMEMLIMIT).
					minBase = cluster.DefaultMinKVBlockCacheBytes
				}
				base = clampInt64(
					percentOf(nodeTotal, pct),
					minBase,
					pct*pebbleCacheMaxBytesPerPercent,
				)
			}
		}
	}
	var kvDBs, queueReplicas int
	if (c.KVShardCount > 0 || !c.hasBootstrapShards()) && kvPebbleEnabled {
		kvDBs = c.effectiveKVPebblePoolDBs()
	}
	if c.Tuning.QueueV2 {
		if (c.QueueShardCount > 0 || !c.hasBootstrapShards()) && queuePebbleEnabled {
			queueReplicas = c.effectiveQueuePebblePoolDBs()
		}
	} else if c.QueueShardCount > 0 && queuePebbleEnabled {
		queueReplicas = c.estimateQueueReplicasPerNode()
	}
	if kvDBs == 0 && queueReplicas == 0 {
		return base, nil
	}
	kvMemTableBytes := c.Tuning.KVMemTableBytes
	if kvMemTableBytes == 0 {
		kvMemTableBytes = cluster.DefaultKVMemTableBytes
	}
	queueMemTableBytes := c.Tuning.QueueColdIndexMemTableBytes
	if queueMemTableBytes == 0 {
		queueMemTableBytes = cluster.DefaultQueueColdIndexMemTableBytes
	}
	req, err := cluster.RequiredSharedPebbleCacheBytes(
		cluster.DefaultMinKVBlockCacheBytes,
		kvDBs,
		int64(kvMemTableBytes),
		queueReplicas,
		int64(queueMemTableBytes),
	)
	if err != nil {
		return 0, err
	}
	return max(base, req), nil
}

func (c Config) planNodeMemoryBudget() (cluster.NodeMemoryPlan, int64, error) {
	unknownReplicas := c.isJoiningUnknownClusterSize() || !c.hasBootstrapShards()

	var runReplicas, queueReplicas, kvReplicas, idemReplicas int
	if unknownReplicas {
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
	if kvReplicas > 0 && !c.Tuning.KVUseMemEngine {
		kvPebbleReplicas = kvReplicas
	}
	if queueReplicas > 0 && !c.Tuning.QueueUseMemColdIndex {
		queuePebbleReplicas = queueReplicas
	}

	var kvCacheBytes int64
	if kvPebbleReplicas > 0 || queuePebbleReplicas > 0 ||
		(!c.hasBootstrapShards() && ((!c.Tuning.KVUseMemEngine && c.ShardKinds.Accepts(cluster.ShardKindKV)) || (!c.Tuning.QueueUseMemColdIndex && c.ShardKinds.Accepts(cluster.ShardKindQueue)))) {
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

	walMaxPending := c.Admission.WALMaxPendingBytes
	if walMaxPending < 0 {
		walMaxPending = 0
	} else if walMaxPending == 0 {
		walMaxPending = cluster.DefaultWALMaxPendingBytes
	}

	perShardMaxQueue := c.Tuning.QueueArenaMaxBytes
	if perShardMaxQueue < 0 {
		perShardMaxQueue = 0
	}

	budgetCfg := cluster.NodeMemoryBudgetConfig{
		NodeTotalBytes:             c.Admission.NodeMemoryTotalBytes,
		RunReplicas:                runReplicas,
		QueueReplicas:              queueReplicas,
		KVReplicas:                 kvReplicas,
		IdemReplicas:               idemReplicas,
		NodeRunArenaBudgetBytes:    c.Admission.NodeRunArenaBudgetBytes,
		NodeQueueArenaBudgetBytes:  c.Admission.NodeQueueArenaBudgetBytes,
		KVCacheBytes:               kvCacheBytes,
		IdemPebbleCacheBytes:       idemCacheBytes,
		NodeTailBudgetBytes:        c.Admission.NodeTailBudgetBytes,
		NodeStagingBudgetBytes:     c.Admission.NodeStagingBudgetBytes,
		WALMaxPendingBytes:         walMaxPending,
		PerShardMaxRunArenaBytes:   int64(c.Tuning.RunArenaBytes),
		PerShardMaxQueueArenaBytes: perShardMaxQueue,
		KVUsesMemEngine:            c.Tuning.KVUseMemEngine,
		QueueUsesMemColdIndex:      c.Tuning.QueueUseMemColdIndex,
		QueueV2:                    c.Tuning.QueueV2,
		UnknownReplicaCounts:       unknownReplicas,
	}

	if runReplicas == 0 {
		plan, err := cluster.PlanNodeMemoryBudget(budgetCfg)
		return plan, 0, err
	}
	if c.Tuning.RunIndexBudgetBytes > 0 {
		budgetCfg.RunIndexBudgetBytes = c.Tuning.RunIndexBudgetBytes
		plan, err := cluster.PlanNodeMemoryBudget(budgetCfg)
		return plan, c.Tuning.RunIndexBudgetBytes, err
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
		opts := make([]engine.Option, 0, len(c.Tuning.EngineOpts)+4)
		opts = append(opts, c.Tuning.EngineOpts...)
		opts = append(opts, engine.WithRunIndexBudget(engine.NewRunIndexBudget(cluster.MinAutoRunIndexBudgetBytes)))
		if c.Tuning.RunMaxRuns > 0 {
			opts = append(opts, engine.WithMaxRuns(c.Tuning.RunMaxRuns))
		}
		if c.Tuning.RunIndexSprigs > 0 {
			opts = append(opts, engine.WithNumSprigs(c.Tuning.RunIndexSprigs))
		}
		if c.Tuning.RunArenaBytes > 0 {
			opts = append(opts, engine.WithArenaBytes(c.Tuning.RunArenaBytes))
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
	if c.Admission.NodeMemoryTotalBytes == 0 {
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
		TLSConfig:                 c.Security.TLSConfig,
		ServerTLSConfig:           cmp.Or(c.Security.ServerTLS, c.Security.TLSConfig),
		ClientTLSConfig:           cmp.Or(c.Security.ClientTLS, c.Security.TLSConfig),
		AuthToken:                 c.Security.AuthToken,
		AcceptedAuthTokens:        c.Security.AcceptedAuthTokens,
		LoopbackOnly:              c.Security.LoopbackOnly,
		Logger:                    logr,
		MaxConcurrentReplHandlers: max(512, 8*totalShards),
		MaxConcurrentBulkHandlers: max(256, 4*totalShards),
		MaxNodeBulkRecvBytes:      cluster.DefaultNodeBulkRecvBudgetBytes(),
	}
	// a joining node can receive queue shards even when QueueShardCount is zero.
	// parked ClaimWork calls must leave bulk handlers for snapshots and reads.
	joining := c.NoBootstrap || len(c.Join) > 0 || len(c.Seeds) > 0
	if c.QueueShardCount > 0 || ((joining || c.ShardKinds != 0) && c.ShardKinds.Accepts(cluster.ShardKindQueue)) {
		effectiveClaimWorkLimit := c.Tuning.ClaimWorkLimit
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
	if c.Observability.Metrics == "" {
		c.Observability.Metrics = MetricsPrometheus
	}
	if c.Tuning.DrainTimeout <= 0 {
		c.Tuning.DrainTimeout = defaultDrainTimeout
	}
	if c.Tuning.PebbleMaxConcurrentCompactions == 0 {
		c.Tuning.PebbleMaxConcurrentCompactions = cluster.DefaultPebbleMaxConcurrentCompactions
	}
	if c.Tuning.IdemPebbleCacheBytes == 0 {
		if resolved, err := c.resolvedIdemPebbleCacheBytes(); err == nil && resolved > 0 {
			c.Tuning.IdemPebbleCacheBytes = resolved
		} else {
			c.Tuning.IdemPebbleCacheBytes = cluster.DefaultIdemPebbleCacheBytes
		}
	}
	if c.Tuning.KVCacheBytes == 0 {
		if resolved, err := c.resolvedKVCacheBytes(); err == nil && resolved > 0 {
			c.Tuning.KVCacheBytes = resolved
		} else {
			c.Tuning.KVCacheBytes = cluster.DefaultKVCacheBytes
		}
	}
	if c.Tuning.KVMemTableBytes == 0 {
		c.Tuning.KVMemTableBytes = cluster.DefaultKVMemTableBytes
	}
	if c.Tuning.QueueColdIndexMemTableBytes == 0 {
		c.Tuning.QueueColdIndexMemTableBytes = cluster.DefaultQueueColdIndexMemTableBytes
	}
	if c.Tuning.QueueArenaMaxBytes == 0 {
		c.Tuning.QueueArenaMaxBytes = queueengine.DefaultQueueArenaMaxBytes
	}
	if c.Tuning.QueueReadyHubMaxEntries == 0 {
		c.Tuning.QueueReadyHubMaxEntries = queueengine.DefaultReadyHubMaxEntries
	}
	if c.Tuning.QueueReadyHubMaxEntriesPerScope == 0 {
		c.Tuning.QueueReadyHubMaxEntriesPerScope = queueengine.DefaultReadyHubMaxEntriesPerScope
	}
	if c.Tuning.QueueReadyHubMaxEntriesPerL1 == 0 {
		c.Tuning.QueueReadyHubMaxEntriesPerL1 = queueengine.DefaultReadyHubMaxEntriesPerL1
	}
	if c.Admission.WALMaxPendingBytes == 0 {
		c.Admission.WALMaxPendingBytes = cluster.DefaultWALMaxPendingBytes
	}
	if c.Tuning.WALStripes == 0 {
		c.Tuning.WALStripes = 1
	}
	if hasRun, _, _, _ := c.activeShardKinds(); c.Tuning.RunIndexBudgetBytes == 0 && hasRun {
		if _, resolved, err := c.planNodeMemoryBudget(); err == nil {
			c.Tuning.RunIndexBudgetBytes = resolved
		} else {
			c.Tuning.RunIndexBudgetBytes = cluster.DefaultAutoRunIndexBudgetBytes()
		}
	}
	if !c.Admission.DisableDiskAdmission {
		if c.Admission.MinFreeDiskBytes == 0 {
			minFree := cluster.DefaultMinFreeDiskBytes
			if c.Tuning.WALSegmentBytes > 0 {
				if twoSegs := uint64(c.Tuning.WALSegmentBytes) * 2; twoSegs > minFree {
					minFree = twoSegs
				}
			}
			c.Admission.MinFreeDiskBytes = minFree
		}
		if c.Admission.DiskRejectUsedPct == 0 {
			c.Admission.DiskRejectUsedPct = cluster.DefaultDiskRejectUsedPct
		}
		if c.Admission.DiskRecoverUsedPct == 0 {
			c.Admission.DiskRecoverUsedPct = min(cluster.DefaultDiskRecoverUsedPct, max(1, c.Admission.DiskRejectUsedPct-5))
		}
		if c.Admission.DiskProbeInterval == 0 {
			c.Admission.DiskProbeInterval = cluster.DefaultDiskProbeInterval
		}
	}
	if c.Tuning.ClaimWorkLimit == 0 {
		c.Tuning.ClaimWorkLimit = cluster.DefaultClaimWorkLimit
	}
	if c.Tuning.MaxConcurrentCatchups == 0 {
		c.Tuning.MaxConcurrentCatchups = cluster.DefaultMaxConcurrentCatchups
	}
	if c.Tuning.CatchupBandwidthBytesPerSec == 0 {
		c.Tuning.CatchupBandwidthBytesPerSec = DefaultCatchupBandwidthBytesPerSec
	}
	if c.Tuning.CatchupFlushBytesPerSec == 0 {
		c.Tuning.CatchupFlushBytesPerSec = DefaultCatchupFlushBytesPerSec
	}
	if c.Clock == nil {
		c.Clock = sys.NewRealClock()
	}
	return c
}

func (c Config) resolvedCatchupRates() (download, flush int64) {
	return max(0, c.Tuning.CatchupBandwidthBytesPerSec), max(0, c.Tuning.CatchupFlushBytesPerSec)
}

// ClientTransport returns a *tcp.Transport configured with this Config's client
// TLS, AuthToken, and LoopbackOnly settings for dialing nodes in this cluster.
func (c Config) ClientTransport() *tcp.Transport {
	return tcp.New(tcp.Config{
		ClientTLSConfig: cmp.Or(c.Security.ClientTLS, c.Security.TLSConfig),
		AuthToken:       c.Security.AuthToken,
		LoopbackOnly:    c.Security.LoopbackOnly,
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
	memLimitTuner              *cluster.MemLimitTuner
	replicaHealthFn            func(shardID uint32) replicaHealth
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
	lastQueueColdGate          map[uint32]queueColdGateSample
	lastQueueV2                queueV2MetricsState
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
		"wal_stripes":     st.WALStripes,
	}
	if st.LeaderAddr != "" {
		details["leader_addr"] = st.LeaderAddr
	}
	if st.Reason != "" {
		details["reason"] = st.Reason
	}
	if st.WALHalted {
		details["wal_halted"] = true
		details["halted_wal_stripes"] = st.HaltedWALStripes
	}
	if st.DiskFull {
		details["disk_full"] = true
	}
	if st.UnhealthyShards > 0 {
		details["unhealthy_shards"] = st.UnhealthyShards
	}
	if st.ApplyStalledShards > 0 {
		details["apply_stalled_shards"] = st.ApplyStalledShards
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
	memPlan, effectiveRunIdx, err := cfg.planNodeMemoryBudget()
	if err != nil {
		return fmt.Errorf("clusterfx: plan node memory budget: %w", err)
	}
	var (
		appliedGoMemLimit    int64
		skippedGoMemLimitEnv bool
	)
	if cfg.Admission.ApplyProcessGoMemLimit {
		appliedGoMemLimit, skippedGoMemLimitEnv = cluster.ApplyGoMemLimit(memPlan.StartupGoMemLimit())
	}
	_, hasQueue, hasKV, hasIdem := cfg.activeShardKinds()
	effectiveQueueArenaBudget := memPlan.NodeQueueArenaBudgetBytes
	if cfg.Tuning.QueueArenaMaxBytes < 0 {
		effectiveQueueArenaBudget = 0
	}
	var effectiveKVCacheBytes, effectiveIdemCacheBytes int64
	if (hasKV && !cfg.Tuning.KVUseMemEngine) || (hasQueue && !cfg.Tuning.QueueUseMemColdIndex) {
		effectiveKVCacheBytes = cfg.Tuning.KVCacheBytes
	}
	if hasIdem {
		effectiveIdemCacheBytes = cfg.Tuning.IdemPebbleCacheBytes
	}
	s.logr.Info("configured node memory budget",
		"node_id", cfg.NodeID,
		"node_total", memPlan.NodeTotalBytes,
		"off_heap_reserved", memPlan.OffHeapReservedBytes,
		"run_arena_budget", memPlan.NodeRunArenaBudgetBytes,
		"run_index_budget", effectiveRunIdx,
		"queue_arena_budget", effectiveQueueArenaBudget,
		"queue_finalize_budget", memPlan.NodeQueueFinalizeBudgetBytes,
		"kv_cache_bytes", effectiveKVCacheBytes,
		"idem_cache_bytes", effectiveIdemCacheBytes,
		"go_mem_limit", appliedGoMemLimit,
		"recommended_go_mem_limit", memPlan.RecommendedGoMemLimit,
		"apply_process_go_mem_limit", cfg.Admission.ApplyProcessGoMemLimit,
		"skipped_env", skippedGoMemLimitEnv,
	)

	var slogr *slog.Logger
	if s.logr != nil {
		slogr = s.logr.SLog()
	}
	if slogr == nil {
		slogr = slog.Default()
	}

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

	boundAddr, err := tr.ListenPooled(cfg.BindAddr, func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, *[]byte, func(*[]byte), error) {
		if rc := s.raftCoordPtr.Load(); rc != nil {
			respID, respPayload, handled, rpcErr := rc.HandleDiscoveryRPC(rpcCtx, msgID, payload)
			if handled {
				return respID, respPayload, nil, nil, rpcErr
			}
		}
		n := s.nodePtr.Load()
		if n == nil {
			return 0, nil, nil, nil, cluster.ErrPeerUnavailable
		}
		return n.HandleRPCPooled(rpcCtx, msgID, payload)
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
			ID:                      cfg.NodeID,
			Addr:                    advertiseAddr,
			RaftAddr:                cfg.RaftAddr,
			RaftAdvertiseAddr:       cfg.RaftAdvertiseAddr,
			Peers:                   peers,
			NoBootstrap:             cfg.NoBootstrap,
			Join:                    cfg.Join,
			BootstrapExpect:         raftBootstrapExpect,
			DNSResolver:             cfg.Tuning.DNSResolver,
			Transport:               tr,
			DiscoveryInterval:       cfg.Tuning.DiscoveryInterval,
			DiscoveryTimeout:        cfg.Tuning.DiscoveryTimeout,
			DataDir:                 filepath.Join(cfg.DataDir, "raft"),
			InMemory:                cfg.Tuning.InMemoryRaft,
			Clock:                   cfg.Clock,
			LeaseTTL:                cfg.Tuning.LeaseTTL,
			MaxDrift:                cfg.Tuning.MaxDrift,
			TLSConfig:               cfg.Security.TLSConfig,
			RaftServerTLS:           cmp.Or(cfg.Security.RaftServerTLS, cfg.Security.ServerTLS, cfg.Security.TLSConfig),
			RaftClientTLS:           cmp.Or(cfg.Security.RaftClientTLS, cfg.Security.ClientTLS, cfg.Security.TLSConfig),
			LoopbackOnly:            cfg.Security.LoopbackOnly,
			Logger:                  s.logr.With("component", "raft"),
			MetricsInterval:         cfg.Observability.MetricsInterval,
			VoterReplaceAfter:       cfg.Tuning.VoterReplaceAfter,
			DisableAutoVoterReplace: cfg.Tuning.DisableAutoVoterReplace,
			TuneRaft:                cfg.Tuning.TuneRaft,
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
			Transport:    tr,
			LeaseTTL:     cfg.Tuning.LeaseTTL,
			MaxDrift:     cfg.Tuning.MaxDrift,
			StepInterval: cfg.Tuning.StepInterval,
			Logger:       slogr.With("component", "controller"),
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
			Transport:   tr,
			Seeds:       cfg.Seeds,
			DNSResolver: cfg.Tuning.DNSResolver,
			Clock:       cfg.Clock,
			Logger:      slogr.With("component", "remote_coordinator"),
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
	nodeRunArenaBudget := cfg.Admission.NodeRunArenaBudgetBytes
	if nodeRunArenaBudget == 0 {
		nodeRunArenaBudget = memPlan.NodeRunArenaBudgetBytes
	}
	nodeQueueArenaBudget := cfg.Admission.NodeQueueArenaBudgetBytes
	if nodeQueueArenaBudget == 0 && cfg.Tuning.QueueArenaMaxBytes >= 0 {
		nodeQueueArenaBudget = memPlan.NodeQueueArenaBudgetBytes
	}
	nodeQueueFinalizeBudget := memPlan.NodeQueueFinalizeBudgetBytes
	nodeTailBudget := cfg.Admission.NodeTailBudgetBytes
	if nodeTailBudget == 0 {
		nodeTailBudget = memPlan.NodeTailBudgetBytes
	}
	nodeStagingBudget := cfg.Admission.NodeStagingBudgetBytes
	if nodeStagingBudget == 0 {
		nodeStagingBudget = memPlan.NodeStagingBudgetBytes
	}
	catchupBandwidth, catchupFlush := cfg.resolvedCatchupRates()

	nodeCfg := cluster.NodeConfig{
		NodeID:                          cfg.NodeID,
		Addr:                            advertiseAddr,
		AZ:                              cfg.AZ,
		ShardKinds:                      cfg.ShardKinds,
		BootID:                          cfg.BootID,
		Voter:                           isVoter,
		RF:                              nodeRF,
		DataDir:                         cfg.DataDir,
		WALDir:                          cfg.WALDir,
		Clock:                           cfg.Clock,
		Coordinator:                     s.coord,
		Controller:                      s.ctrl,
		Transport:                       tr,
		Logger:                          slogr.With("component", "node"),
		WALSegmentBytes:                 cfg.Tuning.WALSegmentBytes,
		WALStripes:                      cfg.Tuning.WALStripes,
		WALDelay:                        cfg.Tuning.WALDelay,
		WALMaxPendingBytes:              cfg.Admission.WALMaxPendingBytes,
		NodeMemoryTotalBytes:            cfg.Admission.NodeMemoryTotalBytes,
		NodeRunArenaBudgetBytes:         nodeRunArenaBudget,
		NodeQueueArenaBudgetBytes:       nodeQueueArenaBudget,
		NodeQueueFinalizeBudgetBytes:    nodeQueueFinalizeBudget,
		NodeTailBudgetBytes:             nodeTailBudget,
		NodeStagingBudgetBytes:          nodeStagingBudget,
		StuckFenceEscalateBytes:         cfg.Tuning.StuckFenceEscalateBytes,
		StuckFenceEscalateAfter:         cfg.Tuning.StuckFenceEscalateAfter,
		DisableLZ4WAL:                   cfg.Tuning.DisableLZ4WAL,
		ReportInterval:                  cfg.Tuning.ReportInterval,
		KeyTTL:                          cfg.KeyTTL,
		RunMaxRuns:                      cfg.Tuning.RunMaxRuns,
		RunIndexSprigs:                  cfg.Tuning.RunIndexSprigs,
		RunArenaBytes:                   cfg.Tuning.RunArenaBytes,
		RunFlushAge:                     cfg.Tuning.RunFlushAge,
		RunHighWaterMark:                cfg.Tuning.RunHighWaterMark,
		RunMaintInterval:                cfg.Tuning.RunMaintInterval,
		RunIndexBudgetBytes:             cfg.Tuning.RunIndexBudgetBytes,
		EngineOpts:                      cfg.Tuning.EngineOpts,
		PebbleMaxConcurrentCompactions:  cfg.Tuning.PebbleMaxConcurrentCompactions,
		PebbleTargetByteDeletionRate:    cfg.Tuning.PebbleTargetByteDeletionRate,
		IdemPebbleCacheBytes:            cfg.Tuning.IdemPebbleCacheBytes,
		KVUseMemEngine:                  cfg.Tuning.KVUseMemEngine,
		KVPebblePoolDBs:                 cfg.Tuning.KVPebblePoolDBs,
		KVCacheBytes:                    cfg.Tuning.KVCacheBytes,
		KVMemTableBytes:                 cfg.Tuning.KVMemTableBytes,
		QueueUseMemCold:                 cfg.Tuning.QueueUseMemCold,
		QueueUseMemColdIndex:            cfg.Tuning.QueueUseMemColdIndex,
		QueueColdIndexMemTableBytes:     cfg.Tuning.QueueColdIndexMemTableBytes,
		QueueV2:                         cfg.Tuning.QueueV2,
		QueuePebblePoolDBs:              cfg.Tuning.QueuePebblePoolDBs,
		QueueDirectColdLeadMS:           cfg.Tuning.QueueDirectColdLeadMS,
		QueueMaxSegmentsPerSST:          cfg.Tuning.QueueMaxSegmentsPerSST,
		QueueMaxSSTDueSpanMS:            cfg.Tuning.QueueMaxSSTDueSpanMS,
		QueueColdLogSegmentBytes:        cfg.Tuning.QueueColdLogSegmentBytes,
		QueueColdLogSealIdleAge:         cfg.Tuning.QueueColdLogSealIdleAge,
		QueueReadPoolMaxBytes:           cfg.Tuning.QueueReadPoolMaxBytes,
		QueueReadPoolMaxTenantBytes:     cfg.Tuning.QueueReadPoolMaxTenantBytes,
		QueueArenaMaxBytes:              cfg.Tuning.QueueArenaMaxBytes,
		QueueReadyHubMaxEntries:         cfg.Tuning.QueueReadyHubMaxEntries,
		QueueReadyHubMaxEntriesPerScope: cfg.Tuning.QueueReadyHubMaxEntriesPerScope,
		QueueReadyHubMaxEntriesPerL1:    cfg.Tuning.QueueReadyHubMaxEntriesPerL1,
		ClaimWorkLimit:                  cfg.Tuning.ClaimWorkLimit,
		MaxConcurrentCatchups:           cfg.Tuning.MaxConcurrentCatchups,
		CatchupBandwidthBytesPerSec:     catchupBandwidth,
		CatchupFlushBytesPerSec:         catchupFlush,
		MountConcurrency:                cfg.Tuning.MountConcurrency,
		AckTimeout:                      cfg.Tuning.AckTimeout,
		TimeoutEvictAfter:               cfg.Tuning.TimeoutEvictAfter,
		TopKSampleRate:                  cfg.Observability.TopKSampleRate,
		ReplMaxInFlightBatches:          cfg.Tuning.ReplMaxInFlightBatches,
		ReplMaxInFlightBulkBatches:      cfg.Tuning.ReplMaxInFlightBulkBatches,
		ReplMaxInFlightBytes:            cfg.Tuning.ReplMaxInFlightBytes,
		ReplMaxBulkBatchBytes:           cfg.Tuning.ReplMaxBulkBatchBytes,
	}
	if !cfg.Admission.DisableDiskAdmission {
		nodeCfg.MinFreeDiskBytes = cfg.Admission.MinFreeDiskBytes
		nodeCfg.DiskRejectUsedPct = cfg.Admission.DiskRejectUsedPct
		nodeCfg.DiskRecoverUsedPct = cfg.Admission.DiskRecoverUsedPct
		nodeCfg.DiskProbeInterval = cfg.Admission.DiskProbeInterval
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
	if appliedGoMemLimit > 0 && !cfg.Admission.DisableDynamicGoMemLimit {
		joining := cfg.isJoiningUnknownClusterSize() || !cfg.hasBootstrapShards()
		s.memLimitTuner = cluster.NewMemLimitTuner(node, memPlan, joining)
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			s.memLimitTuner.Run(s.runCtx)
		}()
	}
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
	selfRaftAddr := cmp.Or(s.cfg.RaftAdvertiseAddr, s.cfg.RaftAddr)
	if len(s.cfg.Peers) == 0 {
		// with Join, discovery finds the voters.  a Peers list with only
		// this node sets the voter target in the routing table to 1, and the
		// leader then never promotes a nonvoter to replace a voter.
		if s.cfg.NoBootstrap || len(s.cfg.Join) > 0 {
			return nil
		}
		return []raftcoord.Peer{{
			ID:       s.cfg.NodeID,
			RaftAddr: selfRaftAddr,
			Addr:     advertiseAddr,
			Voter:    true,
		}}
	}
	peers := make([]raftcoord.Peer, 0, len(s.cfg.Peers))
	for _, p := range s.cfg.Peers {
		addr := p.Addr
		raftAddr := p.RaftAddr
		if p.ID == s.cfg.NodeID {
			if addr == "" {
				addr = advertiseAddr
			}
			if raftAddr == "" {
				raftAddr = selfRaftAddr
			}
		}
		peers = append(peers, raftcoord.Peer{
			ID:       p.ID,
			RaftAddr: raftAddr,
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
					Type:                cluster.CmdInit,
					RF:                  rf,
					NumRunShards:        s.cfg.ShardCount,
					NumIdemShards:       s.cfg.IdemShardCount,
					NumKVShards:         s.cfg.KVShardCount,
					NumQueueShards:      s.cfg.QueueShardCount,
					QueuePartitionCount: s.cfg.QueuePartitionCount,
					MinFormatVersion:    cluster.MinSupportedFormatVersion,
				}
				if s.cfg.Tuning.LeaseTTL > 0 {
					cmd.LeaseTTLMS = s.cfg.Tuning.LeaseTTL.Milliseconds()
				}
				if s.cfg.Tuning.MaxDrift > 0 {
					cmd.MaxDriftMS = s.cfg.Tuning.MaxDrift.Milliseconds()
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
	coord := s.currentCoord()
	if coord == nil {
		return false
	}
	tbl := coord.Table()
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

// Stop prepares checkpoints and transfers primaries before closing the node.
// SkipDrain and CutDrain bypass both steps so shutdown can proceed immediately.
func (s *Store) Stop(ctx context.Context) error {
	var stopErr error
	s.stopOnce.Do(func() {
		s.draining.Store(true)
		if !s.cfg.Tuning.SkipDrain && !s.drainCut() && s.startedFlag.Load() && !s.closed.Load() {
			drainStarted := time.Now()
			stopErr = s.drainPrimaries(ctx)
			if s.raftCoord != nil && !s.drainCut() {
				remaining := s.cfg.Tuning.DrainTimeout - time.Since(drainStarted)
				if remaining > 0 {
					if remaining > raftTransferLeadershipTimeout {
						remaining = raftTransferLeadershipTimeout
					}
					raftTransferCtx, cancel := context.WithTimeout(ctx, remaining)
					stopCut := make(chan struct{})
					go func() {
						select {
						case <-s.cut:
							cancel()
						case <-stopCut:
						case <-raftTransferCtx.Done():
						}
					}()
					if err := s.raftCoord.TransferLeadership(raftTransferCtx); err != nil {
						s.logr.Warn("raft leadership transfer during graceful shutdown failed",
							"node_id", s.cfg.NodeID,
							"err", err,
						)
					}
					close(stopCut)
					cancel()
				}
			}
		}
		if closeErr := s.closeAll(); closeErr != nil {
			stopErr = errors.Join(stopErr, closeErr)
		}
	})
	return stopErr
}

// prepareForRestart leaves most of the drain window for primary transfers.
// a partial checkpoint leaves more WAL to replay on the next start.
func (s *Store) prepareForRestart(ctx context.Context, node *cluster.Node) {
	deadline, _ := ctx.Deadline()
	budget := min(5*time.Second, time.Until(deadline)/4)
	if budget <= 0 || ctx.Err() != nil || s.drainCut() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	started := time.Now()
	s.logr.Info("state store checkpointing shards before shutdown while replication continues",
		"node_id", s.cfg.NodeID, "timeout", budget)
	result, err := node.PrepareForRestart(ctx)
	fields := []any{
		"node_id", s.cfg.NodeID, "duration", time.Since(started),
		"shards", result.Shards, "covered", result.Covered, "skipped", result.Skipped,
		"pending", result.Pending, "failed", result.Failed,
	}
	if err != nil || result.Pending > 0 || result.Skipped > 0 {
		s.logr.Warn("state store checkpoint pass incomplete, continuing shutdown", append(fields, "err", err)...)
		return
	}
	s.logr.Info("state store checkpoint pass complete, continuing shutdown", fields...)
}

// drainPrimaries checkpoints before changing the routing table so the node
// can still accept replication batches during the flush.
func (s *Store) drainPrimaries(ctx context.Context) error {
	node := s.nodePtr.Load()
	coord := s.currentCoord()
	if node == nil || coord == nil {
		return nil
	}
	tbl := coord.Table()
	if tbl == nil || len(tbl.Shards) == 0 {
		return nil
	}

	drainCtx, cancel := context.WithTimeout(ctx, s.cfg.Tuning.DrainTimeout)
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
	s.prepareForRestart(drainCtx, node)
	if s.drainCut() {
		return nil
	}
	tbl = coord.Table()
	if tbl == nil {
		return nil
	}

	// Mark this node Drain=true (scoped to this boot ID) so the controller
	// does not re-elect or re-transfer primaries back to us while we drain.
	// On restart with a fresh boot ID, registration automatically clears Drain.
	if row, ok := tbl.Node(s.cfg.NodeID); ok && !row.Drain && !row.Removed {
		updated, err := node.ProposeForward(drainCtx, cluster.Command{
			Type:        cluster.CmdSetNodeDegraded,
			NodeID:      s.cfg.NodeID,
			Drain:       new(true),
			DrainBootID: node.BootID(),
		})
		if err != nil {
			s.logr.Warn("failed to mark node draining in routing table; continuing primary transfers best-effort",
				"node_id", s.cfg.NodeID,
				"err", err,
			)
		} else if updated != nil {
			tbl = updated
		}
	}

	primaries := make([]cluster.ShardRow, 0)
	for _, sr := range tbl.ShardsForNode(s.cfg.NodeID) {
		if sr.Primary == s.cfg.NodeID && len(transferTargets(sr, s.cfg.NodeID)) > 0 {
			primaries = append(primaries, sr)
		}
	}

	limit := defaultDrainConcurrency
	if s.cfg.Tuning.MountConcurrency > 0 {
		limit = s.cfg.Tuning.MountConcurrency
	}
	transferred, failed, err := drainPrimaryShards(
		drainCtx,
		s.cfg.NodeID,
		primaries,
		limit,
		coord.Table,
		node.SendTransferPrimary,
		drainTransferInProgressPoll,
	)

	s.logr.Info("state store node drained",
		"node_id", s.cfg.NodeID,
		"transferred", transferred,
		"failed", failed,
		"duration", time.Since(started),
		"err", err,
	)
	return err
}

func drainPrimaryShards(
	ctx context.Context,
	selfID string,
	primaries []cluster.ShardRow,
	concurrency int,
	tableFn func() *cluster.Table,
	transferFn func(ctx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error,
	pollInterval time.Duration,
) (int64, int64, error) {
	if len(primaries) == 0 {
		return 0, 0, nil
	}
	if concurrency <= 0 {
		concurrency = defaultDrainConcurrency
	}

	var (
		mu           sync.Mutex
		transferErrs []error
		transferred  atomic.Int64
		failed       atomic.Int64
	)

	maxConcurrent := min(concurrency, len(primaries))
	sem := make(chan struct{}, maxConcurrent)
	var wg sync.WaitGroup
	undispatchedFrom := len(primaries)

dispatchLoop:
	for shardIdx, initial := range primaries {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			undispatchedFrom = shardIdx
			break dispatchLoop
		}
		if ctx.Err() != nil {
			<-sem
			undispatchedFrom = shardIdx
			break dispatchLoop
		}
		wg.Add(1)
		go func(shardIdx int, initial cluster.ShardRow) {
			defer wg.Done()
			defer func() { <-sem }()

			ok, err := drainShardPrimary(
				ctx,
				selfID,
				shardIdx,
				initial,
				tableFn,
				transferFn,
				pollInterval,
			)
			if ok {
				transferred.Add(1)
			} else if err != nil {
				failed.Add(1)
				mu.Lock()
				transferErrs = append(transferErrs, err)
				mu.Unlock()
			}
		}(shardIdx, initial)
	}
	wg.Wait()

	if undispatchedFrom < len(primaries) {
		drainErr := ctx.Err()
		if drainErr == nil {
			drainErr = context.Canceled
		}
		var latestTbl *cluster.Table
		if tableFn != nil {
			latestTbl = tableFn()
		}
		for _, sr := range primaries[undispatchedFrom:] {
			if latestTbl != nil {
				cur, ok := latestTbl.Shard(sr.ShardID)
				if !ok || cur.Primary != selfID {
					transferred.Add(1)
					continue
				}
			}
			failed.Add(1)
			transferErrs = append(transferErrs, fmt.Errorf("shard %d: %w", sr.ShardID, drainErr))
		}
	}

	return transferred.Load(), failed.Load(), errors.Join(transferErrs...)
}

func drainShardPrimary(
	ctx context.Context,
	selfID string,
	shardIdx int,
	initial cluster.ShardRow,
	tableFn func() *cluster.Table,
	transferFn func(ctx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error,
	pollInterval time.Duration,
) (bool, error) {
	if pollInterval <= 0 {
		pollInterval = drainTransferInProgressPoll
	}
	sr := initial
	refresh := func() bool {
		if tableFn == nil {
			return sr.Primary == selfID
		}
		latest := tableFn()
		if latest == nil {
			return sr.Primary == selfID
		}
		cur, ok := latest.Shard(initial.ShardID)
		if !ok {
			return false
		}
		sr = cur
		return sr.Primary == selfID
	}
	if !refresh() {
		return true, nil
	}
	targets := transferTargets(sr, selfID)
	if len(targets) == 0 {
		return false, nil
	}
	var lastErr error
	staleTermRetries := 0
	for attempt := 0; attempt < len(targets); {
		if ctx.Err() != nil {
			if lastErr != nil {
				return false, fmt.Errorf("shard %d: %w (last error: %w)", sr.ShardID, ctx.Err(), lastErr)
			}
			return false, fmt.Errorf("shard %d: %w", sr.ShardID, ctx.Err())
		}
		target := targets[(shardIdx+attempt)%len(targets)]
		err := transferFn(ctx, selfID, sr.ShardID, target, sr.Term)
		if err == nil || errors.Is(err, cluster.ErrNotPrimary) {
			return true, nil
		}
		if errors.Is(err, cluster.ErrTermStale) {
			// ErrTermStale can mean either another node took over at a higher
			// term or this node is still primary at a newer term than sr.Term.
			// Refresh the routing table before deciding leadership moved off.
			prevTerm := sr.Term
			lastErr = fmt.Errorf("shard %d -> %s: %w", sr.ShardID, target, err)
			if !refresh() {
				return true, nil
			}
			if tableFn == nil {
				return false, lastErr
			}
			if sr.Term == prevTerm || staleTermRetries > 0 {
				// Poll briefly while the local cached table catches up with the
				// replica's term/ownership change (and avoid spinning on rapid
				// consecutive term bumps).
				timer := time.NewTimer(pollInterval)
				select {
				case <-ctx.Done():
					timer.Stop()
					return false, fmt.Errorf("shard %d: %w (last error: %w)", sr.ShardID, ctx.Err(), lastErr)
				case <-timer.C:
				}
				if !refresh() {
					return true, nil
				}
			}
			staleTermRetries++
			targets = transferTargets(sr, selfID)
			if len(targets) == 0 {
				return false, lastErr
			}
			if sr.Term != prevTerm {
				attempt = 0
			}
			continue
		}
		staleTermRetries = 0
		if errors.Is(err, cluster.ErrTransferInProgress) {
			// A concurrent controller-initiated transfer (or replica control
			// task) is already in flight on this shard. Wait for it to finish
			// instead of failing the shard and closing the node prematurely.
			lastErr = fmt.Errorf("shard %d -> %s: %w", sr.ShardID, target, err)
			if !refresh() {
				return true, nil
			}
			timer := time.NewTimer(pollInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return false, fmt.Errorf("shard %d: %w (last error: %w)", sr.ShardID, ctx.Err(), lastErr)
			case <-timer.C:
			}
			if !refresh() {
				return true, nil
			}
			targets = transferTargets(sr, selfID)
			if len(targets) == 0 {
				return false, lastErr
			}
			continue
		}
		lastErr = fmt.Errorf("shard %d -> %s: %w", sr.ShardID, target, err)
		attempt++
		if attempt < len(targets) {
			if !refresh() {
				return true, nil
			}
			targets = transferTargets(sr, selfID)
			if len(targets) == 0 {
				return false, lastErr
			}
		}
	}
	return false, lastErr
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
		var err error
		if rc, ok := s.coord.(*raftcoord.RaftCoordinator); ok {
			// Store.Stop already handled (or deliberately skipped/cut) Raft
			// leadership transfer; avoid a redundant or unwanted 2s transfer wait.
			err = rc.CloseImmediate()
		} else {
			err = s.coord.Close()
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

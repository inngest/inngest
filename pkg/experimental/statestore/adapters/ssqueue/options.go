package ssqueue

import (
	"context"
	"time"

	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/queue"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/jonboulle/clockwork"
)

const (
	// KindQueueShard identifies statestore-backed queue shards.
	KindQueueShard enums.QueueShardKind = "statestore"

	// DefaultShardName is the default shard name when WithName is omitted.
	DefaultShardName = "statestore"

	// DefaultIdempotencyTTL retains post-dequeue item idempotency markers for
	// 30m in the companion KV store to suppress duplicate re-enqueues.
	// Higher: longer deduplication window, at the cost of larger KV footprint.
	// Lower: less KV storage, at the cost of allowing duplicate re-enqueues sooner.
	DefaultIdempotencyTTL = 30 * time.Minute

	// DefaultPriorityWeight assigns a baseline scheduling weight (100, out of
	// 1..65535) to scopes without an explicit priority override, leaving ample
	// headroom both above and below for relative prioritization.
	DefaultPriorityWeight uint16 = 100

	// defaultClaimBatchSize caps items requested per ClaimWork RPC (32). Doubled
	// from 16 to amortize ClaimWork + ConfirmLease round-trips across larger
	// worker batches while keeping per-claim payload and lease-confirm sizes bounded.
	// Higher: fewer claim RPCs under steady backlog, at the cost of larger bulk
	// responses and more items provisionally held if a worker rejects mid-batch.
	// Lower: finer-grained work distribution across workers, at the cost of
	// higher ClaimWork/ConfirmLease RPC rate.
	defaultClaimBatchSize = 32
	// defaultClaimPollTimeout bounds local/embedded ClaimWork long-poll waits
	// (100ms) for responsive shutdown and SimClock tests without network RTT.
	// Higher: fewer idle local poll loops, at the cost of slower non-cancel wakes.
	// Lower: faster local polling, at the cost of higher idle CPU.
	defaultClaimPollTimeout = 100 * time.Millisecond
	// defaultProvisionalLeaseTTL inherits stqueue.DefaultProvisionalLeaseTTL (2s)
	// for two-phase cluster claims before ConfirmLease.
	defaultProvisionalLeaseTTL = stqueue.DefaultProvisionalLeaseTTL
	// defaultClusterClaimWorkParkSlice inherits stqueue.MaxClaimWorkParkSlice
	// (15s) to minimize idle long-poll RPC churn across cluster queue shards.
	defaultClusterClaimWorkParkSlice = stqueue.MaxClaimWorkParkSlice
	// defaultClusterClosedRetryBackoff throttles scanner retries (50ms) when a
	// cluster shard or transport transiently closes so loops do not spin-burn CPU.
	defaultClusterClosedRetryBackoff = 50 * time.Millisecond
	// defaultClusterShardRefreshInterval controls how often cluster scanners
	// poll for newly added/removed queue shards (1s).
	// Higher: less table-check overhead, at the cost of slower discovery of new
	// shards; lower: faster topology pickup, at the cost of more refresh checks.
	defaultClusterShardRefreshInterval = time.Second
	// defaultReadySelectorTopN and defaultReadySelectorScopeCap inherit
	// stqueue.DefaultReadySelectorTopN (128) and DefaultReadySelectorScopeCap (4)
	// for embedded ReadyHub selection parity with cluster shards.
	defaultReadySelectorTopN     = stqueue.DefaultReadySelectorTopN
	defaultReadySelectorScopeCap = stqueue.DefaultReadySelectorScopeCap
	// defaultMaintenanceInterval sets the embedded local shard maintenance tick
	// (50ms) matching cluster.DefaultQueueLeaderInterval for consistent L0
	// promotion and lease-scavenge responsiveness.
	defaultMaintenanceInterval = 50 * time.Millisecond
	// defaultAckBatchSize caps concurrent Shard.Dequeue lease acks coalesced
	// into one AckLeaseBatch RPC (32, capped at stqueue.MaxLeaseBatchItems).
	// Matching defaultClaimBatchSize cuts completion RPCs and WAL records by
	// 10-32x under high concurrency while keeping batch payloads bounded.
	// Higher: fewer AckLeaseBatch RPCs under heavy load, at the cost of larger
	// per-RPC payloads. Lower: smaller RPCs, at the cost of higher completion
	// RPC and WAL rate. Values <= 1 disable batching.
	defaultAckBatchSize = 32
	// defaultAckBatchWindow bounds how long the ack micro-batcher lingers after
	// the first queued completion before flushing a partial batch (1ms).
	// Higher: fuller batches at moderate RPS, at the cost of added completion
	// latency. Lower: lower latency at light load, at the cost of smaller
	// batches and higher RPC/WAL rate. Values <= 0 disable batching.
	defaultAckBatchWindow = time.Millisecond
	// defaultNodeProcessConcurrency caps how many claimed batches a single
	// ClaimWorkNode poller can process concurrently (constraint checks,
	// ConfirmLeaseBatch, Dispatch) while keeping only 1 parked ClaimWorkNode
	// RPC per storage node. Values <= 1 run claimed batches synchronously
	// inline on the poller goroutine.
	defaultNodeProcessConcurrency = 16
	// defaultMigrationLockCacheTTL bounds how long the scanner caches
	// IsMigrationLocked KV lookups per FunctionID across batches (250ms).
	// Lookup errors are never cached (fail-closed). Values <= 0 disable
	// cross-batch caching (per-batch deduplication remains active).
	defaultMigrationLockCacheTTL = 250 * time.Millisecond
)

// PriorityWeightFunc optionally computes an enqueue-time scheduling weight
// (1..65535; 0 means inherit default) for an item's L4 scope.
type PriorityWeightFunc func(ctx context.Context, item queue.QueueItem) uint16

// BucketKey describes the key-queue routing pointer derived for a QueueItem.
// Callers using WithBucketFunc receive the default computed BucketKey and may
// override Scope (L1..L4), BucketVer, BucketID, KeyHash, or KeySample based on
// tenant info (e.g. AccountID/WorkspaceID/AppID/FunctionID), plan tier, or
// custom item metadata.
type BucketKey struct {
	Scope     stqueue.ScopePath
	BucketVer uint32
	BucketID  uint64
	KeyHash   uint64
	KeySample []byte
}

// PointerKey converts b to a stqueue.PointerKey.
func (b BucketKey) PointerKey() stqueue.PointerKey {
	return stqueue.PointerKey{
		Scope:     b.Scope,
		BucketVer: b.BucketVer,
		BucketID:  b.BucketID,
		KeyHash:   b.KeyHash,
	}
}

// BucketCountFunc returns the number of key-queue buckets for an item based on
// tenant scope (L1..L4) or item metadata (e.g. 2 for Free, 8 for $99, 16 for
// $499, 1<<16..1<<22 for Enterprise).
//
// Returning 0 uses the exact 64-bit KeyHash (unbounded per-key buckets).
// Returning N > 0 maps keyed items into N logical buckets (KeyHash = rawKeyHash % N)
// with N folded into BucketID (so plan transitions like 4 -> 16 never collide
// with legacy buckets, while legacy buckets drain and auto-prune to 0 bytes).
// Buckets are created lazily on first enqueue and pruned immediately when empty,
// so configuring 2^21 buckets has zero cost when empty.
type BucketCountFunc func(ctx context.Context, scope stqueue.ScopePath, item queue.QueueItem) uint32

// BucketFunc optionally overrides the default key-queue bucket for an item.
// It receives defaultKey (computed by DefaultBucketKeyForItem and any
// BucketCountFunc) so callers can selectively customize specific tenants
// (L1..L4) or fields and return defaultKey unchanged for everything else.
type BucketFunc func(ctx context.Context, item queue.QueueItem, defaultKey BucketKey) BucketKey

// Option configures an ssqueue.Shard.
type Option func(*options)

type options struct {
	name                  string
	clock                 sys.Clock
	kv                    KVBackend
	idempotencyTTL        time.Duration
	priorityProfile       PriorityProfile
	priorityWeightFn      PriorityWeightFunc
	bucketCountFn         BucketCountFunc
	bucketFn              BucketFunc
	sequentialFn          func(queue.QueueItem) bool
	log                   logger.Logger
	shardAssignmentConfig queue.ShardAssignmentConfig
	queueOpts             []queue.QueueOpt

	claimBatchSize         int
	claimPollTimeout       time.Duration
	claimPollTimeoutSet    bool
	provisionalLeaseTTL    time.Duration
	leaseTTL               time.Duration
	ackBatchSize           int
	ackBatchWindow         time.Duration
	nodeProcessConcurrency int
	migrationLockCacheTTL  time.Duration
	readySelectorTopN       int
	readySelectorScopeCap   int
	readyHubMaxEntriesPerL1 int
	maintenanceInterval     time.Duration
	clientID              string
	shardID               uint32
	vshard                coldqueue.VShardID
	walDelay              time.Duration
	tableOptions          *queueengine.TableOptions
}

func defaultOptions() options {
	return options{
		name:                  DefaultShardName,
		clock:                 sys.NewRealClock(),
		idempotencyTTL:        DefaultIdempotencyTTL,
		priorityProfile:       DefaultPriorityProfile(),
		log:                   logger.StdlibLogger(context.Background()),
		claimBatchSize:        defaultClaimBatchSize,
		claimPollTimeout:      defaultClaimPollTimeout,
		provisionalLeaseTTL:   defaultProvisionalLeaseTTL,
		leaseTTL:              queue.QueueLeaseDuration,
		ackBatchSize:           defaultAckBatchSize,
		ackBatchWindow:         defaultAckBatchWindow,
		nodeProcessConcurrency: defaultNodeProcessConcurrency,
		migrationLockCacheTTL:  defaultMigrationLockCacheTTL,
		readySelectorTopN:      defaultReadySelectorTopN,
		readySelectorScopeCap: defaultReadySelectorScopeCap,
		maintenanceInterval:   defaultMaintenanceInterval,
		shardID:               1,
		vshard:                1,
	}
}

func applyOptions(opts []Option) options {
	o := defaultOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.name == "" {
		o.name = DefaultShardName
	}
	if o.clock == nil {
		o.clock = sys.NewRealClock()
	}
	if o.log == nil {
		o.log = logger.StdlibLogger(context.Background())
	}
	if o.claimBatchSize <= 0 {
		o.claimBatchSize = defaultClaimBatchSize
	}
	if o.claimPollTimeout <= 0 {
		o.claimPollTimeout = defaultClaimPollTimeout
	}
	if o.provisionalLeaseTTL <= 0 {
		o.provisionalLeaseTTL = defaultProvisionalLeaseTTL
	}
	if o.leaseTTL <= 0 {
		o.leaseTTL = queue.QueueLeaseDuration
	}
	if o.ackBatchSize > stqueue.MaxLeaseBatchItems {
		o.ackBatchSize = stqueue.MaxLeaseBatchItems
	}
	if o.readySelectorTopN <= 0 {
		o.readySelectorTopN = defaultReadySelectorTopN
	}
	if o.readySelectorScopeCap <= 0 {
		o.readySelectorScopeCap = defaultReadySelectorScopeCap
	}
	if o.maintenanceInterval <= 0 {
		o.maintenanceInterval = defaultMaintenanceInterval
	}
	if o.clientID == "" {
		o.clientID = o.name
	}
	o.priorityProfile = o.priorityProfile.Normalized()
	return o
}

// WithName sets the shard name returned by Shard.Name().
func WithName(name string) Option {
	return func(o *options) {
		o.name = name
	}
}

// WithClock sets the statestore sys.Clock used by the shard, local backend,
// and embedded KV store.
func WithClock(clk sys.Clock) Option {
	return func(o *options) {
		o.clock = clk
	}
}

// WithClockwork adapts a clockwork.Clock (used by pkg/execution/queue tests)
// to sys.Clock for deterministic time control.
func WithClockwork(clk clockwork.Clock) Option {
	return func(o *options) {
		if clk != nil {
			o.clock = newClockworkSysClock(clk)
		}
	}
}

// WithKV supplies a custom KVBackend for debounce, role/shard leases, and
// migration locks.
func WithKV(kv KVBackend) Option {
	return func(o *options) {
		o.kv = kv
	}
}

// WithIdempotencyTTL overrides the default 30-minute post-dequeue idempotency
// window recorded atomically in stqueue's bounded seenRing. Values above 30
// minutes (stqueue.MaxSeenRingTTLMS) are capped at 30 minutes; longer
// deduplication windows are caller-managed outside the queue. A zero or
// negative value disables post-dequeue idempotency unless an item specifies its
// own IdempotencyPeriod.
func WithIdempotencyTTL(ttl time.Duration) Option {
	return func(o *options) {
		o.idempotencyTTL = ttl
	}
}

// WithPriorityWeightFunc configures a callback that computes an optional
// enqueue-time scheduling priority weight for each item's L4 scope.
func WithPriorityWeightFunc(fn PriorityWeightFunc) Option {
	return func(o *options) {
		o.priorityWeightFn = fn
	}
}

// WithBucketCountFunc configures a tenant-aware key-queue bucket count function
// (e.g. 4 for Free, 16 for $99, 64 for $499, 1<<16..1<<21 for Enterprise).
// Empty buckets are created lazily and pruned when empty, so large bucket counts
// incur zero cost when unused.
func WithBucketCountFunc(fn BucketCountFunc) Option {
	return func(o *options) {
		o.bucketCountFn = fn
	}
}

// WithBucketFunc configures a custom key-queue bucketing function.
func WithBucketFunc(fn BucketFunc) Option {
	return func(o *options) {
		o.bucketFn = fn
	}
}

// WithSequentialFunc optionally marks items whose pointers should enforce
// strict sequential FIFO processing (at most 1 in-progress item per pointer).
func WithSequentialFunc(fn func(queue.QueueItem) bool) Option {
	return func(o *options) {
		o.sequentialFn = fn
	}
}

// WithLogger sets the logger used by the shard and scanner.
func WithLogger(l logger.Logger) Option {
	return func(o *options) {
		o.log = l
	}
}

// WithShardAssignmentConfig configures the shard's executor assignment group
// and concurrency returned by Shard.ShardAssignmentConfig().
func WithShardAssignmentConfig(cfg queue.ShardAssignmentConfig) Option {
	return func(o *options) {
		o.shardAssignmentConfig = cfg
	}
}

// WithQueueOptions attaches pkg/execution/queue domain options (such as
// PartitionConstraintConfigGetter, PartitionPausedGetter, CapacityManager,
// AllowQueues, DenyQueues, IdempotencyTTLFunc) for scanner eligibility checks
// and standalone shard usage.
func WithQueueOptions(qopts ...queue.QueueOpt) Option {
	return func(o *options) {
		o.queueOpts = append(o.queueOpts, qopts...)
	}
}

// WithClaimBatchSize caps how many due items a single ClaimWork call claims
// from the selected pointer.
func WithClaimBatchSize(n int) Option {
	return func(o *options) {
		o.claimBatchSize = n
	}
}

// WithClaimPollTimeout sets the per-call long-poll timeout for ClaimWork.
func WithClaimPollTimeout(d time.Duration) Option {
	return func(o *options) {
		o.claimPollTimeout = d
		o.claimPollTimeoutSet = true
	}
}

// WithProvisionalLeaseTTL sets the short provisional lease TTL used during
// constraint checks before ConfirmLease or UnclaimAndPark.
func WithProvisionalLeaseTTL(d time.Duration) Option {
	return func(o *options) {
		o.provisionalLeaseTTL = d
	}
}

// WithLeaseTTL sets the confirmed item lease duration (defaults to
// queue.QueueLeaseDuration).
func WithLeaseTTL(d time.Duration) Option {
	return func(o *options) {
		o.leaseTTL = d
	}
}

// WithAckBatchSize sets the maximum number of concurrent Shard.Dequeue lease
// acknowledgments coalesced into a single AckLeaseBatch RPC (default 32,
// capped at stqueue.MaxLeaseBatchItems). Passing n <= 1 disables ack batching
// and sends each acknowledgment via AckLease directly.
func WithAckBatchSize(n int) Option {
	return func(o *options) {
		o.ackBatchSize = n
	}
}

// WithAckBatchWindow sets how long Shard.Dequeue waits after the first queued
// ack before flushing a partial batch (default 1ms). Passing d <= 0 disables
// ack batching and sends each acknowledgment via AckLease directly.
func WithAckBatchWindow(d time.Duration) Option {
	return func(o *options) {
		o.ackBatchWindow = d
	}
}

// WithNodeProcessConcurrency sets the maximum number of claimed batches
// processed concurrently per storage node in ClaimWorkNode cluster mode
// (default 16) while keeping 1 ClaimWorkNode poller per storage node.
// Passing n <= 1 keeps synchronous inline execution on the poller goroutine.
func WithNodeProcessConcurrency(n int) Option {
	return func(o *options) {
		o.nodeProcessConcurrency = n
	}
}

// WithMigrationLockCacheTTL sets the short cross-batch TTL for caching
// IsMigrationLocked KV lookups per FunctionID in the scanner (default 250ms).
// Lookup errors are never cached (fail-closed). Passing d <= 0 disables
// cross-batch caching.
func WithMigrationLockCacheTTL(d time.Duration) Option {
	return func(o *options) {
		o.migrationLockCacheTTL = d
	}
}

// WithPriorityProfile configures tunable L1 (account billing-tier) and L2
// (production vs non-production environment) priority weights used by Shard's
// priority helper methods. Any zero field falls back to DefaultPriorityProfile().
func WithPriorityProfile(p PriorityProfile) Option {
	return func(o *options) {
		o.priorityProfile = p.Normalized()
	}
}

// WithReadySelectorConfig configures the 75% weighted-priority candidate pool
// size (topN) and per-function scope cap (scopeCap) for embedded readyHub.
func WithReadySelectorConfig(topN, scopeCap int) Option {
	return func(o *options) {
		o.readySelectorTopN = topN
		o.readySelectorScopeCap = scopeCap
	}
}

// WithReadyHubMaxEntriesPerL1 caps total selectable and deferred ready
// pointers retained per L1 tenant in the embedded ReadyHub (0 = unbounded).
// Multi-tenant deployments running with bounded ReadyHub should set this so a
// single high-function-count tenant cannot crowd out smaller tenants.
func WithReadyHubMaxEntriesPerL1(max int) Option {
	return func(o *options) {
		if max < 0 {
			max = 0
		}
		o.readyHubMaxEntriesPerL1 = max
	}
}

// WithMaintenanceInterval sets the background leader maintenance cadence
// (PromoteDue, Scavenge, UnparkExpired) for embedded shards.
func WithMaintenanceInterval(d time.Duration) Option {
	return func(o *options) {
		o.maintenanceInterval = d
	}
}

// WithClientID sets the opaque ClientID recorded on leases for
// ClientDeathStats observability.
func WithClientID(id string) Option {
	return func(o *options) {
		o.clientID = id
	}
}

// WithShardID sets the numeric shard/vshard IDs for durable embedded shards.
func WithShardID(shardID uint32, vshard coldqueue.VShardID) Option {
	return func(o *options) {
		o.shardID = shardID
		o.vshard = vshard
	}
}

// WithTableOptions allows overriding low-level queueengine.TableOptions on
// embedded shards (e.g. arena sizing or K_hot tuning in tests).
func WithTableOptions(t queueengine.TableOptions) Option {
	return func(o *options) {
		cp := t
		o.tableOptions = &cp
	}
}

// WithWALDelay sets how long the WAL can collect writes before syncing a batch.
// durable embedded shards wait for that sync before returning success.
func WithWALDelay(d time.Duration) Option {
	return func(o *options) {
		if d > 0 {
			o.walDelay = d
		}
	}
}

// clockworkSysClock adapts a clockwork.Clock to sys.Clock.
type clockworkSysClock struct {
	clk   clockwork.Clock
	start time.Time
}

func newClockworkSysClock(clk clockwork.Clock) *clockworkSysClock {
	return &clockworkSysClock{
		clk:   clk,
		start: clk.Now(),
	}
}

func (c *clockworkSysClock) Now() time.Time         { return c.clk.Now() }
func (c *clockworkSysClock) NowMS() int64           { return c.clk.Now().UnixMilli() }
func (c *clockworkSysClock) MonoNow() time.Duration { return c.clk.Now().Sub(c.start) }
func (c *clockworkSysClock) AfterFunc(d time.Duration, fn func()) sys.Timer {
	return c.clk.AfterFunc(d, fn)
}

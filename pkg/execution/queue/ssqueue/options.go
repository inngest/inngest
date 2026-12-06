package ssqueue

import (
	"context"
	"time"

	"github.com/inngest/inngest/pkg/enums"
	"github.com/inngest/inngest/pkg/execution/queue"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/inngest/inngest/pkg/statestore/coldqueue"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/jonboulle/clockwork"
	"github.com/oklog/ulid/v2"
)

const (
	// KindQueueShard identifies statestore-backed queue shards.
	KindQueueShard enums.QueueShardKind = "statestore"

	// DefaultShardName is the default shard name when WithName is omitted.
	DefaultShardName = "statestore"

	// DefaultIdempotencyTTL is the default post-dequeue idempotency window (30m).
	DefaultIdempotencyTTL = 30 * time.Minute

	// DefaultPriorityWeight is the default scheduling weight when no scope or
	// pointer priority override is configured.
	DefaultPriorityWeight uint16 = 100

	defaultClaimBatchSize              = 16
	defaultClaimPollTimeout            = 100 * time.Millisecond
	defaultProvisionalLeaseTTL         = stqueue.DefaultProvisionalLeaseTTL
	defaultClusterClaimWorkParkSlice   = stqueue.MaxClaimWorkParkSlice
	defaultClusterClosedRetryBackoff   = 50 * time.Millisecond
	defaultClusterShardRefreshInterval = time.Second
	defaultReadySelectorTopN           = stqueue.DefaultReadySelectorTopN
	defaultReadySelectorScopeCap       = stqueue.DefaultReadySelectorScopeCap
	defaultMaintenanceInterval         = 50 * time.Millisecond
	defaultSingletonReconcileGrace     = 30 * time.Second
	defaultSingletonReconcileInterval  = 15 * time.Second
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
// tenant scope (L1..L4) or item metadata (e.g. 4 for Free, 16 for $99, 64 for
// $499, 1<<16..1<<21 for Enterprise).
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
	priorityWeightFn      PriorityWeightFunc
	bucketCountFn         BucketCountFunc
	bucketFn              BucketFunc
	sequentialFn          func(queue.QueueItem) bool
	log                   logger.Logger
	shardAssignmentConfig queue.ShardAssignmentConfig
	queueOpts             []queue.QueueOpt

	claimBatchSize        int
	claimPollTimeout      time.Duration
	claimPollTimeoutSet   bool
	provisionalLeaseTTL   time.Duration
	leaseTTL              time.Duration
	readySelectorTopN     int
	readySelectorScopeCap int
	maintenanceInterval   time.Duration
	clientID              string
	shardID               uint32
	vshard                coldqueue.VShardID
	walDelay                      time.Duration
	tableOptions                  *stqueue.TableOptions
	singletonReconcileGrace       time.Duration
	singletonReconcileInterval    time.Duration
	singletonReconcileIntervalSet bool
	singletonRunStateChecker      func(ctx context.Context, runID ulid.ULID) (finishedOrAbsent bool, err error)
}

func defaultOptions() options {
	return options{
		name:                  DefaultShardName,
		clock:                 sys.NewRealClock(),
		idempotencyTTL:        DefaultIdempotencyTTL,
		log:                   logger.StdlibLogger(context.Background()),
		claimBatchSize:        defaultClaimBatchSize,
		claimPollTimeout:      defaultClaimPollTimeout,
		provisionalLeaseTTL:   defaultProvisionalLeaseTTL,
		leaseTTL:              queue.QueueLeaseDuration,
		readySelectorTopN:     defaultReadySelectorTopN,
		readySelectorScopeCap: defaultReadySelectorScopeCap,
		maintenanceInterval:        defaultMaintenanceInterval,
		singletonReconcileGrace:    defaultSingletonReconcileGrace,
		singletonReconcileInterval: defaultSingletonReconcileInterval,
		shardID:                    1,
		vshard:                     1,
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
	if o.readySelectorTopN <= 0 {
		o.readySelectorTopN = defaultReadySelectorTopN
	}
	if o.readySelectorScopeCap <= 0 {
		o.readySelectorScopeCap = defaultReadySelectorScopeCap
	}
	if o.maintenanceInterval <= 0 {
		o.maintenanceInterval = defaultMaintenanceInterval
	}
	if o.singletonReconcileGrace <= 0 {
		o.singletonReconcileGrace = defaultSingletonReconcileGrace
	}
	if !o.singletonReconcileIntervalSet && o.singletonReconcileInterval <= 0 {
		o.singletonReconcileInterval = defaultSingletonReconcileInterval
	}
	if o.clientID == "" {
		o.clientID = o.name
	}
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

// WithKV supplies a custom KVBackend for debounce, singleton, role/shard
// leases, and migration locks.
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

// WithReadySelectorConfig configures the 75% weighted-priority candidate pool
// size (topN) and per-function scope cap (scopeCap) for embedded readyHub.
func WithReadySelectorConfig(topN, scopeCap int) Option {
	return func(o *options) {
		o.readySelectorTopN = topN
		o.readySelectorScopeCap = scopeCap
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

// WithTableOptions allows overriding low-level stqueue.TableOptions on
// embedded shards (e.g. arena sizing or K_hot tuning in tests).
func WithTableOptions(t stqueue.TableOptions) Option {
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

// WithSingletonReconcileGrace sets the minimum elapsed time between Pass 1 and
// Pass 2 of Shard.ReconcileSingletons before an empty singleton lock is
// released. Defaults to 30s (longer than failover/staged-commit windows).
func WithSingletonReconcileGrace(d time.Duration) Option {
	return func(o *options) {
		if d > 0 {
			o.singletonReconcileGrace = d
		}
	}
}

// WithSingletonReconcileInterval sets the background cadence for automatic
// Shard.ReconcileSingletons passes when KVBackend implements KVListBackend.
// Defaults to 15s; pass <= 0 to disable the background loop.
func WithSingletonReconcileInterval(d time.Duration) Option {
	return func(o *options) {
		o.singletonReconcileInterval = d
		o.singletonReconcileIntervalSet = true
	}
}

// WithSingletonRunStateChecker configures the external run state store check
// consulted alongside OutstandingJobCount by Shard.ReconcileSingletons.
// Returning (true, nil) means the run is finished or absent; (false, nil) means
// the run is still active; any non-nil error fails closed and keeps the lock.
func WithSingletonRunStateChecker(fn func(ctx context.Context, runID ulid.ULID) (finishedOrAbsent bool, err error)) Option {
	return func(o *options) {
		o.singletonRunStateChecker = fn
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

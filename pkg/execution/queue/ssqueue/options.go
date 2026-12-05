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

	defaultClaimBatchSize        = 16
	defaultClaimPollTimeout      = 100 * time.Millisecond
	defaultProvisionalLeaseTTL   = 5 * time.Second
	defaultReadySelectorTopN     = 64
	defaultReadySelectorScopeCap = 4
	defaultMaintenanceInterval   = 50 * time.Millisecond
)

// PriorityWeightFunc optionally computes an enqueue-time scheduling weight
// (1..65535; 0 means inherit default) for an item's L4 scope.
type PriorityWeightFunc func(ctx context.Context, item queue.QueueItem) uint16

// Option configures an ssqueue.Shard.
type Option func(*options)

type options struct {
	name                  string
	clock                 sys.Clock
	kv                    KVBackend
	idempotencyTTL        time.Duration
	priorityWeightFn      PriorityWeightFunc
	sequentialFn          func(queue.QueueItem) bool
	log                   logger.Logger
	shardAssignmentConfig queue.ShardAssignmentConfig
	queueOpts             []queue.QueueOpt

	claimBatchSize        int
	claimPollTimeout      time.Duration
	provisionalLeaseTTL   time.Duration
	leaseTTL              time.Duration
	readySelectorTopN     int
	readySelectorScopeCap int
	maintenanceInterval   time.Duration
	clientID              string
	shardID               uint32
	vshard                coldqueue.VShardID
	tableOptions          *stqueue.TableOptions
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
// leases, migration locks, and post-dequeue idempotency tombstones.
func WithKV(kv KVBackend) Option {
	return func(o *options) {
		o.kv = kv
	}
}

// WithIdempotencyTTL overrides the default 30-minute post-dequeue idempotency
// tombstone TTL. A zero or negative value disables post-dequeue tombstones
// unless an item specifies its own IdempotencyPeriod.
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
	}
}

// WithProvisionalLeaseTTL sets the short provisional lease TTL held during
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

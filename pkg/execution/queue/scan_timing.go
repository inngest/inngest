package queue

import (
	"context"
	"math/rand"
	"sync/atomic"
	"time"

	"github.com/inngest/inngest/pkg/logger"
	"golang.org/x/time/rate"
)

// One token at most, even after a long idle period.
var scanLogLimiter = rate.NewLimiter(10, 1)

type scanTimingKey struct{}
type partitionTimingKey struct{}

// Each account scans independently. A scan can return before all partitions
// finish on capacity loss, so only publish a completed partition's timings.
type scanTiming struct {
	start                            time.Time
	lua, migration, paused, priority time.Duration
	checks, stale                    int
	slowest                          atomic.Pointer[partitionTiming]
}

type partitionTiming struct {
	total, lease, peek, iterate, requeue time.Duration
	peeked                               int
	// Items within one partition can lease concurrently.
	constraints, leased atomic.Int64
}

// RecordPartitionPeek records the serial phases of a Redis partition peek.
func RecordPartitionPeek(ctx context.Context, lua, migration, paused, priority time.Duration, checks, stale int) {
	if t, ok := ctx.Value(scanTimingKey{}).(*scanTiming); ok {
		t.lua, t.migration, t.paused, t.priority = lua, migration, paused, priority
		t.checks, t.stale = checks, stale
	}
}

func (t *scanTiming) record(p *partitionTiming) {
	for old := t.slowest.Load(); old == nil || p.total > old.total; old = t.slowest.Load() {
		if t.slowest.CompareAndSwap(old, p) {
			return
		}
	}
}

func (t *scanTiming) log(ctx context.Context, shard, kind string, partitions int, peek time.Duration) {
	total := time.Since(t.start)
	sample := 1
	switch {
	case total < 100*time.Millisecond:
		sample = 1000
	case total < 500*time.Millisecond:
		sample = 100
	case total < time.Second:
		sample = 10
	}
	if (sample > 1 && rand.Intn(sample) != 0) || !scanLogLimiter.Allow() {
		return
	}
	p := t.slowest.Load()
	if p == nil {
		p = &partitionTiming{}
	}
	logger.StdlibLogger(ctx).Debug("partition scan breakdown",
		"queue_shard", shard, "kind", kind, "partitions", partitions,
		"duration_ms", total.Milliseconds(), "peek_ms", peek.Milliseconds(), "process_ms", (total - peek).Milliseconds(),
		"lua_ms", t.lua.Milliseconds(), "migration_ms", t.migration.Milliseconds(),
		"paused_ms", t.paused.Milliseconds(), "paused_checks", t.checks, "paused_stale", t.stale,
		"priority_ms", t.priority.Milliseconds(),
		"slowest_partition_ms", p.total.Milliseconds(), "partition_lease_ms", p.lease.Milliseconds(),
		"item_peek_ms", p.peek.Milliseconds(), "iterate_ms", p.iterate.Milliseconds(),
		"constraint_config_sum_ms", time.Duration(p.constraints.Load()).Milliseconds(),
		"partition_requeue_ms", p.requeue.Milliseconds(), "items_peeked", p.peeked, "items_leased", p.leased.Load())
}

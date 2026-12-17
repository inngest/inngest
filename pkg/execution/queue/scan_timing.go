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

// Each account scans independently. Only the peek writes the serial timings;
// parallel leases can finish even after the scanner returns on capacity loss.
type scanTiming struct {
	start                            time.Time
	lua, migration, paused, priority time.Duration
	checks, stale                    int
	maxLease, maxConstraints         atomic.Int64
}

// RecordPartitionPeek records the serial phases of a Redis partition peek.
func RecordPartitionPeek(ctx context.Context, lua, migration, paused, priority time.Duration, checks, stale int) {
	if t, ok := ctx.Value(scanTimingKey{}).(*scanTiming); ok {
		t.lua, t.migration, t.paused, t.priority = lua, migration, paused, priority
		t.checks, t.stale = checks, stale
	}
}

func recordMax(dst *atomic.Int64, d time.Duration) {
	for old := dst.Load(); int64(d) > old; old = dst.Load() {
		if dst.CompareAndSwap(old, int64(d)) {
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
	logger.StdlibLogger(ctx).Info("partition scan breakdown",
		"queue_shard", shard, "kind", kind, "partitions", partitions,
		"duration_ms", total.Milliseconds(), "peek_ms", peek.Milliseconds(), "process_ms", (total - peek).Milliseconds(),
		"lua_ms", t.lua.Milliseconds(), "migration_ms", t.migration.Milliseconds(),
		"paused_ms", t.paused.Milliseconds(), "paused_checks", t.checks, "paused_stale", t.stale,
		"priority_ms", t.priority.Milliseconds(), "max_partition_lease_ms", time.Duration(t.maxLease.Load()).Milliseconds(),
		"max_constraint_config_ms", time.Duration(t.maxConstraints.Load()).Milliseconds())
}

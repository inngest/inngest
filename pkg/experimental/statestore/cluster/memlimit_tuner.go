package cluster

import (
	"context"
	"runtime/debug"
	runtimemetrics "runtime/metrics"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/storemetrics"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
)

const memLimitInterval = 5 * time.Second

type goMemory struct {
	limit, live, goal, footprint, nonHeap int64
	gcCPU, totalCPU                       float64
}

func sampleGoMemory() goMemory {
	s := []runtimemetrics.Sample{
		{Name: "/gc/gomemlimit:bytes"},
		{Name: "/gc/heap/live:bytes"},
		{Name: "/gc/heap/goal:bytes"},
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/heap/unused:bytes"},
		{Name: "/memory/classes/heap/free:bytes"},
		{Name: "/cpu/classes/gc/total:cpu-seconds"},
		{Name: "/cpu/classes/total:cpu-seconds"},
	}
	runtimemetrics.Read(s)
	value := func(i int) int64 { return int64(s[i].Value.Uint64()) }
	// GOMEMLIMIT includes stacks and runtime metadata.  released pages
	// no longer count against the limit.
	footprint := value(3) - value(4)
	return goMemory{
		limit: value(0), live: value(1), goal: value(2),
		footprint: footprint, nonHeap: max(0, footprint-value(5)-value(6)-value(7)),
		gcCPU: s[8].Value.Float64(), totalCPU: s[9].Value.Float64(),
	}
}

type memLimitBounds struct {
	floor, ceiling, unallocated, margin int64
}

func memoryBounds(g goMemory, p memoryPressure, pools memoryPools, growth int64) memLimitBounds {
	// a mapping or index reservation does not prove that its pages are resident.
	// never credit more than the process RSS outside the Go runtime.
	used := min(pools.used, max(0, p.rss-g.footprint))
	unallocated := max(0, pools.capacity-used)
	borrow := int64(0)
	if pools.mounted && p.complete && !p.high && !p.critical {
		// keep at least three quarters of the commitment and two intervals
		// of observed growth available for writes between samples.
		borrow = min(unallocated/4, percentOf(p.limit, 10), max(0, unallocated-2*growth))
	}
	reserved := pools.capacity - borrow
	ceiling := percentOf(p.limit-reserved, goMemLimitHeadroomPercent)
	if !p.static {
		ceiling = min(ceiling, max(0, percentOf(p.limit, maxTotalReservePercent)-reserved))
	}
	// MemAvailable and memory.current already account for resident pages.
	// subtract only the part of the reservation that can still grow.
	margin := max(0, p.available) - (unallocated - borrow)
	if p.available < p.limit {
		ceiling = min(ceiling, g.footprint+percentOf(margin, goMemLimitHeadroomPercent))
	}
	return memLimitBounds{floor: pools.floor, ceiling: ceiling, unallocated: unallocated, margin: margin}
}

// StartupGoMemLimit accounts for host contention at startup.  transient
// pressure must not change the storage budgets used for later shard mounts.
func (plan NodeMemoryPlan) StartupGoMemLimit() int64 {
	if plan.RecommendedGoMemLimit == 0 {
		return 0
	}
	b := memoryBounds(sampleGoMemory(), readMemoryPressure(plan.NodeTotalBytes), startupPools(plan), 0)
	return min(plan.RecommendedGoMemLimit, max(b.floor, b.ceiling))
}

// MemLimitTuner adjusts the process memory limit for one standalone node.
// its owner must stop the loop before closing the node's shared caches.
type MemLimitTuner struct {
	node                    *Node
	plan                    NodeMemoryPlan
	joining                 bool
	previous                goMemory
	lastUsed                int64
	busy                    int
	holdUntil, reclaimAfter time.Duration
}

// NewMemLimitTuner samples the CPU counters at startup so the first interval
// excludes GC work from before the node started.
func NewMemLimitTuner(node *Node, plan NodeMemoryPlan, joining bool) *MemLimitTuner {
	return &MemLimitTuner{node: node, plan: plan, joining: joining, previous: sampleGoMemory()}
}

type memLimitDecision struct {
	memLimitBounds
	limit   int64
	reason  string
	reclaim bool
}

func (t *MemLimitTuner) step(now time.Duration, g goMemory, p memoryPressure, pools memoryPools) memLimitDecision {
	growth := max(0, pools.used-t.lastUsed)
	b := memoryBounds(g, p, pools, growth)
	d := memLimitDecision{memLimitBounds: b, limit: g.limit}
	total := g.totalCPU - t.previous.totalCPU
	gc := g.gcCPU - t.previous.gcCPU
	t.previous, t.lastUsed = g, pools.used

	// a floor above the ceiling means the planned buffers no longer fit.
	// keep the floor visible and never increase the limit under pressure.
	ceiling := max(b.floor, b.ceiling)
	critical := p.critical || b.margin <= 0
	if critical || p.high || b.margin < percentOf(p.limit, 5) || b.ceiling < b.floor {
		t.busy = 0
		d.reason = "pressure"
		liveFloor := g.nonHeap + percentOf(g.live, 115)
		target := max(percentOf(g.limit, 75), liveFloor)
		if critical {
			d.reason = "critical"
			target = liveFloor
			if now >= t.reclaimAfter {
				d.reclaim = true
				t.reclaimAfter = now + time.Minute
			}
		}
		d.limit = min(g.limit, clampInt64(target, b.floor, ceiling))
		return d
	}
	if g.limit > ceiling {
		t.busy = 0
		d.limit, d.reason = ceiling, "ceiling"
		return d
	}
	if g.limit < b.floor && (p.complete || p.static) {
		t.busy = 0
		t.holdUntil = now + 30*time.Second
		d.limit, d.reason = b.floor, "floor"
		return d
	}
	if t.joining && pools.mounted && (p.complete || p.static) {
		t.joining = false
		replanned := percentOf(p.limit-pools.capacity, goMemLimitHeadroomPercent)
		if target := min(ceiling, replanned); target > g.limit {
			d.limit, d.reason = target, "mounted"
			t.holdUntil = now + 30*time.Second
			return d
		}
	}
	if !p.complete || !pools.mounted || g.live <= 0 || total <= 0 || gc < 0 {
		t.busy = 0
		return d
	}
	fraction := gc / total
	if fraction > 0.03 && g.goal >= percentOf(g.limit, 80) {
		t.busy++
	} else {
		t.busy = 0
	}
	multiplier := int64(250)
	reason := "live_heap"
	if t.busy >= 2 {
		multiplier, reason = 400, "gc_pressure"
	}
	target := clampInt64(g.nonHeap+percentOf(g.live, multiplier), b.floor, ceiling)
	deadband := max(int64(64<<20), percentOf(g.limit, 5))
	if target-g.limit > deadband {
		d.limit, d.reason = min(target, percentOf(g.limit, 115)), reason
		t.holdUntil = now + 30*time.Second
	} else if now >= t.holdUntil && fraction < 0.01 && g.limit > g.nonHeap+percentOf(g.live, 350) && g.limit-target > deadband {
		d.limit, d.reason = max(target, percentOf(g.limit, 95)), "slack"
	}
	return d
}

// Run returns on cancellation.  the node's clock controls the sample interval.
func (t *MemLimitTuner) Run(ctx context.Context) {
	t.run(ctx, readMemoryPressure)
}

func (t *MemLimitTuner) run(ctx context.Context, pressure func(int64) memoryPressure) {
	clock := t.node.clock
	tick := make(chan struct{}, 1)
	timer := clock.AfterFunc(memLimitInterval, func() { tick <- struct{}{} })
	defer timer.Stop()
	skippedEnv := false
	defer func() {
		if !skippedEnv {
			reportMemLimit(context.Background(), memLimitDecision{})
		}
	}()
	reportMemLimit(ctx, memLimitDecision{
		limit:          t.previous.limit,
		memLimitBounds: memLimitBounds{floor: startupPools(t.plan).floor, ceiling: t.previous.limit, unallocated: t.plan.OffHeapReservedBytes},
	})
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			pools := t.node.memoryPools(t.plan)
			g := sampleGoMemory()
			d := t.step(clock.MonoNow(), g, pressure(t.plan.NodeTotalBytes), pools)
			if ctx.Err() != nil {
				return
			}
			if d.limit != g.limit {
				if _, skipped := ApplyGoMemLimit(d.limit); skipped {
					skippedEnv = true
					return
				}
				metrics.RecordCounterMetric(ctx, 1, metrics.CounterOpt{
					PkgName: storemetrics.PkgName, MetricName: "statestore_go_mem_limit_adjustments_total",
					Description: "Changes to the Go memory limit", Tags: map[string]any{"reason": d.reason},
				})
			}
			reportMemLimit(ctx, d)
			if d.reclaim {
				debug.FreeOSMemory()
			}
			timer.Reset(memLimitInterval)
		}
	}
}

func reportMemLimit(ctx context.Context, d memLimitDecision) {
	for _, gauge := range []struct {
		name, description string
		value             int64
	}{
		{"statestore_go_mem_limit_bytes", "Current Go memory limit", d.limit},
		{"statestore_go_mem_limit_ceiling_bytes", "Available memory for Go before applying the floor", d.ceiling},
		{"statestore_go_mem_limit_floor_bytes", "Minimum budget for Go buffers and stacks", d.floor},
		{"statestore_offheap_unallocated_reserved_bytes", "Unused off-heap commitments before borrowing", d.unallocated},
	} {
		metrics.RecordGaugeMetric(ctx, gauge.value, metrics.GaugeOpt{
			PkgName: storemetrics.PkgName, MetricName: gauge.name, Description: gauge.description, Unit: "By",
		})
	}
}

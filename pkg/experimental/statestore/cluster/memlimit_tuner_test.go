package cluster

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func TestMemLimitPressure(t *testing.T) {
	const gb = int64(1 << 30)
	root := t.TempDir()
	proc, cg := filepath.Join(root, "proc"), filepath.Join(root, "cgroup")
	write := func(path, data string) {
		t.Helper()
		path = filepath.Join(root, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte(data), 0600))
	}
	write("proc/meminfo", "MemTotal: 64 GiB\nMemAvailable: 20 GiB\n")
	write("proc/self/statm", "9999 100 0 0\n")
	write("proc/self/cgroup", "0::/parent/node\n")
	write("cgroup/parent/memory.max", "max")
	write("cgroup/parent/memory.high", strconv.FormatInt(32*gb, 10))
	write("cgroup/parent/memory.current", strconv.FormatInt(31*gb, 10))
	write("cgroup/parent/memory.stat", "anon 100\ninactive_file "+strconv.FormatInt(3*gb, 10)+"\n")
	write("cgroup/parent/node/memory.max", strconv.FormatInt(16*gb, 10))
	write("cgroup/parent/node/memory.high", "max")
	write("cgroup/parent/node/memory.current", strconv.FormatInt(15*gb, 10))
	write("cgroup/parent/node/memory.stat", "inactive_file "+strconv.FormatInt(13*gb, 10)+"\n")
	p := linuxMemoryPressure(64*gb, proc, cg)
	require.True(t, p.complete)
	require.Equal(t, 16*gb, p.limit)
	// parent working set = 31 - 3 = 28 GiB -> 4 GiB available (87.5% -> high, not critical);
	// node working set = 15 - 13 = 2 GiB (hot page cache does not trigger critical).
	require.Equal(t, 4*gb, p.available)
	require.Equal(t, int64(100*os.Getpagesize()), p.rss)
	require.True(t, p.high)
	require.False(t, p.critical)

	// Hot page cache pushing memory.current to 96% of limit with low working set
	// must not trigger high or critical pressure.
	write("cgroup/parent/memory.current", strconv.FormatInt(31*gb, 10))
	write("cgroup/parent/memory.stat", "inactive_file "+strconv.FormatInt(25*gb, 10)+"\n")
	p = linuxMemoryPressure(64*gb, proc, cg)
	require.True(t, p.complete)
	require.False(t, p.high)
	require.False(t, p.critical)

	// Missing memory.stat marks the sample incomplete and falls back conservatively to raw current.
	require.NoError(t, os.Remove(filepath.Join(root, "cgroup/parent/memory.stat")))
	p = linuxMemoryPressure(64*gb, proc, cg)
	require.False(t, p.complete)
	require.True(t, p.critical)
	write("cgroup/parent/memory.stat", "inactive_file 0\n")

	write("cgroup/parent/node/memory.max", "max")
	require.Equal(t, 32*gb, detectCgroupMemoryFromFS(filepath.Join(proc, "self/cgroup"), cg, 64*gb))
	write("cgroup/parent/memory.current", strconv.FormatInt(30*gb, 10))
	p = linuxMemoryPressure(64*gb, proc, cg)
	require.True(t, p.critical)
	write("cgroup/parent/memory.current", "invalid")
	write("proc/meminfo", "MemTotal: 64 GiB\nMemAvailable: 0 kB\n")
	p = linuxMemoryPressure(8*gb, proc, cg)
	require.Equal(t, 8*gb, p.limit)
	require.Zero(t, p.available)
	require.True(t, p.critical)
	require.False(t, p.complete)
	for _, line := range []string{"", "123", "0 -100", "1 bad", "1 9223372036854775807"} {
		_, ok := parseStatmRSS([]byte(line), 4096)
		require.False(t, ok)
	}
}

func TestMemLimitV1Pressure(t *testing.T) {
	const gb = int64(1 << 30)
	root := t.TempDir()
	proc, cg := filepath.Join(root, "proc"), filepath.Join(root, "cgroup")
	require.NoError(t, os.MkdirAll(filepath.Join(proc, "self"), 0755))
	require.NoError(t, os.MkdirAll(filepath.Join(cg, "memory", "node"), 0755))
	for path, value := range map[string]string{
		"proc/meminfo":                             "MemTotal: 32 GiB\nMemAvailable: 20 GiB\n",
		"proc/self/statm":                          "100 10",
		"proc/self/cgroup":                         "0::/system.slice/statestore\n5:memory:/node\n",
		"cgroup/memory/memory.limit_in_bytes":      "8589934592",
		"cgroup/memory/memory.usage_in_bytes":      "8053063680",
		"cgroup/memory/memory.stat":                "total_inactive_file 536870912\n",
		"cgroup/memory/node/memory.limit_in_bytes": "4294967296",
		"cgroup/memory/node/memory.usage_in_bytes": "4026531840",
		"cgroup/memory/node/memory.stat":           "total_inactive_file 4026531840\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte(value), 0600))
	}
	// Hybrid cgroup v1+v2 (v2 path has no memory controller) must stay complete
	// and fall back cleanly to v1 working set (usage - total_inactive_file).
	p := linuxMemoryPressure(32*gb, proc, cg)
	require.Equal(t, 4*gb, p.limit)
	require.Equal(t, gb, p.available)
	require.True(t, p.complete)
	require.True(t, p.high)
	require.False(t, p.critical)

	// Hierarchical limit only (unlimited leaf memory.limit_in_bytes) must still
	// evaluate usage_in_bytes against hierarchical_memory_limit.
	require.NoError(t, os.WriteFile(filepath.Join(root, "cgroup/memory/memory.limit_in_bytes"), []byte("9223372036854771712\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "cgroup/memory/node/memory.limit_in_bytes"), []byte("9223372036854771712\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "cgroup/memory/node/memory.usage_in_bytes"), []byte(strconv.FormatInt(3800<<20, 10)+"\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "cgroup/memory/node/memory.stat"), []byte("hierarchical_memory_limit "+strconv.FormatInt(4*gb, 10)+"\ntotal_inactive_file 0\n"), 0600))
	p = linuxMemoryPressure(32*gb, proc, cg)
	require.True(t, p.complete)
	require.Equal(t, 4*gb, p.limit)
	require.True(t, p.high)
	require.True(t, p.critical)
}

func TestMemLimitBounds(t *testing.T) {
	const gb = int64(1 << 30)
	g := goMemory{footprint: 10 * gb}
	p := memoryPressure{limit: 100 * gb, available: 80 * gb, rss: 20 * gb, complete: true}
	pools := memoryPools{capacity: 60 * gb, used: 30 * gb, floor: gb, mounted: true}
	b := memoryBounds(g, p, pools, 0)
	require.Equal(t, 50*gb, b.unallocated)
	require.Equal(t, 40*gb, b.ceiling)
	require.Equal(t, 30*gb, memoryBounds(g, p, pools, 25*gb).ceiling)
	pools.mounted = false
	require.Equal(t, 30*gb, memoryBounds(g, p, pools, 0).ceiling)
	p.available = 55 * gb
	require.Equal(t, g.footprint+percentOf(5*gb, 85), memoryBounds(g, p, pools, 0).ceiling)
	p = memoryPressure{limit: 100 * gb, available: 100 * gb, static: true}
	require.Equal(t, 34*gb, memoryBounds(g, p, pools, 0).ceiling)
}

func TestMemLimitTuner(t *testing.T) {
	const gb = int64(1 << 30)
	clock := sim.NewSimClock(time.Time{})
	tuner := MemLimitTuner{}
	g := goMemory{limit: 10 * gb, live: 4 * gb, goal: 8 * gb}
	p := memoryPressure{limit: 64 * gb, available: 50 * gb, complete: true}
	pools := memoryPools{capacity: 20 * gb, floor: gb, mounted: true}
	tick := func(gc float64) memLimitDecision {
		clock.Advance(memLimitInterval)
		g.totalCPU += 100
		g.gcCPU += gc
		d := tuner.step(clock.MonoNow(), g, p, pools)
		g.limit = d.limit
		return d
	}
	require.Empty(t, tick(4).reason)
	require.Empty(t, tick(0).reason)
	require.Empty(t, tick(4).reason)
	d := tick(4)
	require.Equal(t, "gc_pressure", d.reason)
	require.Equal(t, percentOf(10*gb, 115), d.limit)
	g.live = 2 * gb
	for range 5 {
		require.Empty(t, tick(0).reason)
	}
	require.Equal(t, "slack", tick(0).reason)
	g.limit, g.live = 10*gb, 5*gb
	require.Equal(t, "live_heap", tick(0).reason)
	p.high = true
	previous := g.limit
	require.Equal(t, percentOf(previous, 75), tick(0).limit)
	// Repeated high (non-critical) pressure ticks must not ratchet below liveFloor.
	for range 4 {
		d = tick(0)
	}
	require.Equal(t, g.nonHeap+percentOf(g.live, 115), d.limit)
	p.critical, g.nonHeap = true, 128<<20
	g.limit = 10 * gb
	d = tick(0)
	require.True(t, d.reclaim)
	require.Equal(t, g.nonHeap+percentOf(g.live, 115), d.limit)
	require.False(t, tick(0).reclaim)
	clock.Advance(time.Minute)
	require.True(t, tick(0).reclaim)
	p.available = 0
	d = tick(0)
	require.Less(t, d.ceiling, d.floor)
	require.Equal(t, d.floor, d.limit)
}

func TestMemLimitTunerReservationPressure(t *testing.T) {
	const gb = int64(1 << 30)
	tuner := MemLimitTuner{joining: true}
	g := goMemory{limit: 10 * gb, live: 4 * gb, footprint: 9 * gb}
	p := memoryPressure{limit: 40 * gb, available: 17 * gb, complete: true}
	pools := memoryPools{capacity: 20 * gb, floor: gb, mounted: true}
	d := tuner.step(0, g, p, pools)
	require.Equal(t, "pressure", d.reason)
	require.Equal(t, percentOf(g.limit, 75), d.limit)
	p.available = 16 * gb
	d = tuner.step(memLimitInterval, g, p, pools)
	require.Equal(t, "critical", d.reason)
	require.True(t, d.reclaim)
	require.Equal(t, percentOf(g.live, 115), d.limit)
	p.available, p.complete = 32*gb, false
	pools.capacity = 4 * gb
	require.Empty(t, tuner.step(2*memLimitInterval, g, p, pools).reason)
	require.True(t, tuner.joining)
}

func TestMemLimitTunerJoinAndFallback(t *testing.T) {
	const gb = int64(1 << 30)
	tuner := MemLimitTuner{joining: true}
	p := memoryPressure{limit: 32 * gb, available: 32 * gb, static: true}
	g := goMemory{limit: 10 * gb, live: 9 * gb}
	pools := memoryPools{capacity: 20 * gb, floor: gb}
	step := func() memLimitDecision {
		g.totalCPU++
		return tuner.step(0, g, p, pools)
	}
	require.Empty(t, step().reason)
	pools.capacity, pools.mounted = 4*gb, true
	d := step()
	require.Equal(t, "mounted", d.reason)
	require.Equal(t, percentOf(28*gb, 85), d.limit)
	require.Empty(t, step().reason)
	g.limit = d.limit
	pools.capacity = 20 * gb
	require.Equal(t, percentOf(12*gb, 85), step().limit)
}

func TestMemLimitTunerLoop(t *testing.T) {
	t.Setenv("GOMEMLIMIT", "")
	prev := debug.SetMemoryLimit(math.MaxInt64)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })
	clock := sim.NewSimClock(time.Time{})
	node := &Node{clock: clock}
	plan := NodeMemoryPlan{NodeTotalBytes: 2 << 30, OffHeapReservedBytes: 256 << 20, GoHeapReservedBytes: 128 << 20}
	tuner := NewMemLimitTuner(node, plan, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	const metric = "inngest_statestore_go_mem_limit_adjustments_total"
	tags := map[string]string{"reason": "ceiling"}
	before, _ := clusterMetricValue(t, metric, tags)
	go func() {
		defer close(done)
		tuner.run(ctx, func(total int64) memoryPressure {
			return memoryPressure{limit: total, available: total, complete: true}
		})
	}()
	require.Eventually(t, func() bool { return clock.Pending() == 1 }, time.Second, time.Millisecond)
	clock.Advance(memLimitInterval)
	require.Eventually(t, func() bool { return clock.Pending() == 1 }, time.Second, time.Millisecond)
	limit := debug.SetMemoryLimit(-1)
	require.LessOrEqual(t, limit, percentOf(plan.NodeTotalBytes-plan.OffHeapReservedBytes, 85))
	value, ok := clusterGaugeValue(t, "inngest_statestore_go_mem_limit_bytes", nil)
	require.True(t, ok)
	require.Equal(t, limit, value)
	after, _ := clusterMetricValue(t, metric, tags)
	require.Equal(t, before+1, after)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("tuner did not stop")
	}
	require.Zero(t, clock.Pending())
}

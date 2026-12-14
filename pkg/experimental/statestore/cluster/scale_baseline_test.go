package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
)

// ============================================================================
// Stage 0.1a: Scale Baselines
//
// 1. Per-shard fixed idle cost: Go heap bytes, off-heap bytes, and goroutines
//    for each shard kind (run, idem, kv, queue) in both lightweight SimFS/mem
//    and real disk/Pebble modes.
// 2. Full-list pass tick cost at 16 / 256 / 4,096 shards with 1% active:
//    ReclaimSharedWAL, PersistKVCommitsNow, kvSweepLoop (sweepMountedKVShards),
//    runQueueLeaderPass, and queueMaintLoop (runQueueMaintPass).
// 3. Hot-write ns/op and allocs/op scaling across 16 / 256 / 4,096 shards.
// ============================================================================

type scaleNodeConfig struct {
	numRun                    int
	numIdem                   int
	numKV                     int
	numQueue                  int
	diskMode                  bool
	pureInMemory              bool
	seed                      uint64
	queueFinalizePoolMaxBytes int64
}

type scaleNodeHarness struct {
	clk       *sim.SimClock
	realClk   sys.Clock
	coord     *MemCoordinator
	transport *MemTransport
	node      *Node
	client    *Client
	cancel    context.CancelFunc
	mountDur  time.Duration
}

func newScaleNode(tb testing.TB, cfg scaleNodeConfig) *scaleNodeHarness {
	tb.Helper()

	var clk sys.Clock
	var simClk *sim.SimClock
	if cfg.diskMode {
		clk = sys.NewRealClock()
	} else {
		simClk = sim.NewSimClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
		clk = simClk
	}

	coord := NewMemCoordinator(clk)
	mt := NewMemTransport(clk)
	const nodeID = "scale-n1"
	const addr = "scale-n1:9000"

	leaseTTLMS := int64(60_000)
	if !cfg.diskMode {
		leaseTTLMS = 3_600_000 // 1h lease so SimClock advances in benchmarks never expire the lease
	}

	ctx, cancel := context.WithCancel(context.Background())
	if _, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{{
			ID:     nodeID,
			Addr:   addr,
			AZ:     "az-a",
			BootID: "scale-boot-1",
			Voter:  true,
		}},
		RF:             1,
		NumRunShards:   cfg.numRun,
		NumIdemShards:  cfg.numIdem,
		NumKVShards:    cfg.numKV,
		NumQueueShards: cfg.numQueue,
		LeaseTTLMS:     leaseTTLMS,
	}); err != nil {
		cancel()
		tb.Fatalf("CmdInit(%+v): %v", cfg, err)
	}

	nc := NodeConfig{
		NodeID:                  nodeID,
		Addr:                    addr,
		AZ:                      "az-a",
		BootID:                  "scale-boot-1",
		Voter:                   true,
		RF:                      1,
		Clock:                   clk,
		Coordinator:             coord,
		Transport:               mt.Client(addr),
		ReportInterval:          24 * time.Hour,
		KVCommitPersistInterval: 24 * time.Hour,
		KVSweepInterval:         24 * time.Hour,
		QueueLeaderInterval:     24 * time.Hour,
		QueueMaintInterval:      24 * time.Hour,
		RunMaintInterval:        -1,
		KeyTTL:                  24 * time.Hour,
		MountConcurrency:        min(max(runtime.GOMAXPROCS(0), 4), 16),
	}

	if cfg.diskMode {
		nc.DataDir = tb.TempDir()
		nc.WALDelay = 0
		nc.LZ4WAL = true
		nc.EngineOpts = []engine.Option{
			engine.WithArenaBytes(1 << 20),
			engine.WithMaxRuns(1024),
			engine.WithNumSprigs(4),
		}
		nc.KVCacheBytes = 128 << 20
		nc.KVMinBlockCacheBytes = 16 << 20
		nc.KVMemTableBytes = 1 << 20
		nc.QueueColdIndexMemTableBytes = 1 << 20
		nc.QueueFinalizePoolMaxBytes = 256 << 10
	} else if cfg.pureInMemory {
		nc.InMemory = true
		nc.KeyTTL = 10 * time.Millisecond
		nc.EngineOpts = []engine.Option{
			engine.WithArenaBytes(16 << 20),
			engine.WithMaxRuns(256),
			engine.WithNumSprigs(1),
		}
		nc.KVUseMemEngine = true
		nc.QueueUseMemCold = true
		nc.QueueUseMemColdIndex = true
		nc.QueueFinalizePoolMaxBytes = 64 << 10
	} else {
		seed := cfg.seed
		if seed == 0 {
			seed = 77_000
		}
		nc.WALFS = sim.NewSimFS(sim.NewRand(seed))
		nc.WALDelay = 0
		nc.LZ4WAL = false
		nc.ShardFSFactory = func(shardID uint32, kind ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
			s := seed + uint64(shardID)*131 + uint64(kind)*17
			return sim.NewSimFS(sim.NewRand(s)), nil, sim.NewSimFS(sim.NewRand(s + 1)), nil
		}
		nc.EngineOpts = []engine.Option{
			engine.WithArenaBytes(64 << 10),
			engine.WithMaxRuns(64),
			engine.WithNumSprigs(1),
		}
		nc.KVUseMemEngine = true
		nc.QueueUseMemCold = true
		nc.QueueUseMemColdIndex = true
		nc.QueueFinalizePoolMaxBytes = 64 << 10
	}
	if cfg.queueFinalizePoolMaxBytes != 0 {
		nc.QueueFinalizePoolMaxBytes = cfg.queueFinalizePoolMaxBytes
	}

	node, err := NewNode(nc)
	if err != nil {
		cancel()
		tb.Fatalf("NewNode: %v", err)
	}
	mt.Register(addr, node.HandleRPC)

	tMount := time.Now()
	if err := node.Start(ctx); err != nil {
		cancel()
		_ = node.Close()
		tb.Fatalf("node.Start: %v", err)
	}

	// Wait until all shards are mounted and open.
	totalShards := cfg.numRun + cfg.numIdem + cfg.numKV + cfg.numQueue
	deadline := time.Now().Add(60 * time.Second)
	for {
		tbl := coord.Table()
		openCount := 0
		for _, sr := range tbl.Shards {
			if sr.Primary == nodeID && sr.MinCommittedTerm >= sr.Term {
				if rep := node.Replica(sr.ShardID); rep != nil && rep.IsOpen() {
					openCount++
				}
			}
		}
		if openCount == totalShards {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			_ = node.Close()
			tb.Fatalf("timed out waiting for %d shards to open (opened=%d)", totalShards, openCount)
		}
		time.Sleep(5 * time.Millisecond)
	}
	mountDur := time.Since(tMount)

	client, err := NewClient(ClientConfig{
		Transport:    mt.Client("scale-client"),
		Seeds:        []string{addr},
		Clock:        clk,
		MaxRetries:   3,
		RetryBackoff: 5 * time.Millisecond,
	})
	if err != nil {
		cancel()
		_ = node.Close()
		tb.Fatalf("NewClient: %v", err)
	}
	if _, err := client.RefreshTable(ctx); err != nil {
		cancel()
		_ = client.Close()
		_ = node.Close()
		tb.Fatalf("RefreshTable: %v", err)
	}

	return &scaleNodeHarness{
		clk:       simClk,
		realClk:   clk,
		coord:     coord,
		transport: mt,
		node:      node,
		client:    client,
		cancel:    cancel,
		mountDur:  mountDur,
	}
}

func (h *scaleNodeHarness) close() {
	h.cancel()
	_ = h.client.Close()
	_ = h.node.Close()
	_ = h.coord.Close()
}

func sampleRuntimeFootprint() (goroutines int, heapAlloc, heapInuse uint64, rssBytes int64) {
	for range 3 {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	debug.FreeOSMemory()
	time.Sleep(10 * time.Millisecond)
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return runtime.NumGoroutine(), ms.HeapAlloc, ms.HeapInuse, sampleProcessRSSBytes()
}

// sampleProcessRSSBytes returns the current process resident set size in bytes
// so off-heap C allocations (such as Pebble's C.calloc block cache / tables)
// are captured alongside Go heap stats.
func sampleProcessRSSBytes() int64 {
	if runtime.GOOS == "linux" {
		if raw, err := os.ReadFile("/proc/self/statm"); err == nil {
			fields := strings.Fields(string(raw))
			if len(fields) >= 2 {
				if pages, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
					return pages * int64(os.Getpagesize())
				}
			}
		}
	}
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return 0
	}
	kib, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0
	}
	return kib * 1024
}

func sampleNodeOffHeapBytes(n *Node, kind ShardKind) int64 {
	var total int64
	n.mu.RLock()
	defer n.mu.RUnlock()
	for _, ms := range n.replicas {
		if ms.kind != kind {
			continue
		}
		switch kind {
		case ShardKindRun:
			if ms.eng != nil {
				slabSt := ms.eng.SlabStats()
				idxSt := ms.eng.IndexStats()
				total += int64(slabSt.TotalSlabs)*int64(engine.SlabSize) + idxSt.AllocatedBytes
			}
		case ShardKindQueue:
			if ms.queue != nil {
				if tbl := ms.queue.Table(); tbl != nil {
					total += tbl.ArenaAllocatedBytes() + tbl.FinalizePoolAllocatedBytes()
				}
			}
		}
	}
	return total
}

type idleCostRow struct {
	Mode              string
	Kind              string
	DeltaShards       int
	GoroutinesPerShd  float64
	HeapAllocKiBPerSh float64
	HeapInuseKiBPerSh float64
	OffHeapKiBPerSh   float64
	RSSKiBPerSh       float64
}

// idleChildEnv names the variable that makes TestScaleBaselineIdleCostChild
// mount one scale node and print its footprint.
const idleChildEnv = "STATESTORE_IDLE_CHILD"

// idleChildSample is the footprint of one scale node, measured in its own
// process.  the RSS of a fresh process does not depend on pages that an
// earlier node in the same process freed or reused.
type idleChildSample struct {
	Goroutines int    `json:"goroutines"`
	HeapAlloc  uint64 `json:"heap_alloc"`
	HeapInuse  uint64 `json:"heap_inuse"`
	RSSBytes   int64  `json:"rss_bytes"`
	OffHeap    int64  `json:"off_heap"`
	Leaked     int    `json:"leaked_goroutines"`
}

type idleChildSpec struct {
	Kind  ShardKind `json:"kind"`
	Disk  bool      `json:"disk"`
	Count int       `json:"count"`
	Seed  uint64    `json:"seed"`
}

func (c idleChildSpec) config() scaleNodeConfig {
	cfg := scaleNodeConfig{diskMode: c.Disk, seed: c.Seed}
	switch c.Kind {
	case ShardKindRun:
		cfg.numRun = c.Count
	case ShardKindIdem:
		cfg.numIdem = c.Count
	case ShardKindKV:
		cfg.numKV = c.Count
	case ShardKindQueue:
		cfg.numQueue = c.Count
	}
	return cfg
}

// runIdleChild runs the test binary again with only
// TestScaleBaselineIdleCostChild and reads its IDLECHILD line.
func runIdleChild(tb testing.TB, spec idleChildSpec) idleChildSample {
	tb.Helper()
	raw, err := json.Marshal(spec)
	if err != nil {
		tb.Fatalf("marshal idle child spec: %v", err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestScaleBaselineIdleCostChild$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), idleChildEnv+"="+string(raw))
	out, err := cmd.CombinedOutput()
	if err != nil {
		tb.Fatalf("idle child %s failed: %v\n%s", raw, err, out)
	}
	for _, line := range strings.Split(string(out), "\n") {
		_, js, ok := strings.Cut(line, "IDLECHILD ")
		if !ok {
			continue
		}
		var smp idleChildSample
		if err := json.Unmarshal([]byte(strings.TrimSpace(js)), &smp); err != nil {
			tb.Fatalf("idle child %s bad sample %q: %v", raw, js, err)
		}
		return smp
	}
	tb.Fatalf("idle child %s printed no IDLECHILD line\n%s", raw, out)
	return idleChildSample{}
}

// TestScaleBaselineIdleCostChild runs only as a child of
// TestScaleBaselineIdleCost.  it mounts one scale node, prints its footprint
// and the goroutines left after close.
func TestScaleBaselineIdleCostChild(t *testing.T) {
	raw := os.Getenv(idleChildEnv)
	if raw == "" {
		t.Skip("runs only as a child of TestScaleBaselineIdleCost")
	}
	var spec idleChildSpec
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		t.Fatalf("bad %s=%q: %v", idleChildEnv, raw, err)
	}
	gPre, _, _, _ := sampleRuntimeFootprint()
	h := newScaleNode(t, spec.config())
	var smp idleChildSample
	smp.Goroutines, smp.HeapAlloc, smp.HeapInuse, smp.RSSBytes = sampleRuntimeFootprint()
	smp.OffHeap = sampleNodeOffHeapBytes(h.node, spec.Kind)
	h.close()

	const maxGoroutineSlack = 16
	deadline := time.Now().Add(2 * time.Second)
	for {
		smp.Leaked = runtime.NumGoroutine() - gPre
		if smp.Leaked <= maxGoroutineSlack || time.Now().After(deadline) {
			break
		}
		runtime.GC()
		time.Sleep(25 * time.Millisecond)
	}
	out, err := json.Marshal(smp)
	if err != nil {
		t.Fatalf("marshal idle child sample: %v", err)
	}
	fmt.Printf("IDLECHILD %s\n", out)
}

// measureIdleShardCost mounts a 1-shard node and a (1+delta)-shard node, each
// in a fresh child process, and divides the difference by delta.  the 1-shard
// node removes the one-time cost of a node from every column.
func measureIdleShardCost(tb testing.TB, kind ShardKind, kindName string, diskMode bool, delta int) idleCostRow {
	tb.Helper()
	const maxGoroutineSlack = 16
	base := runIdleChild(tb, idleChildSpec{
		Kind:  kind,
		Disk:  diskMode,
		Count: 1,
		Seed:  10_000 + uint64(kind)*100,
	})
	scaled := runIdleChild(tb, idleChildSpec{
		Kind:  kind,
		Disk:  diskMode,
		Count: 1 + delta,
		Seed:  20_000 + uint64(kind)*100,
	})
	for _, smp := range []idleChildSample{base, scaled} {
		if smp.Leaked > maxGoroutineSlack {
			tb.Errorf("goroutine leak after closing %s (disk=%v) scale node: %d goroutines left (slack=%d)",
				kindName, diskMode, smp.Leaked, maxGoroutineSlack)
		}
	}

	mode := "sim_mem"
	if diskMode {
		mode = "disk_pebble"
	}
	perShard := func(scaled, base int64) float64 { return float64(scaled-base) / float64(delta) }
	return idleCostRow{
		Mode:              mode,
		Kind:              kindName,
		DeltaShards:       delta,
		GoroutinesPerShd:  perShard(int64(scaled.Goroutines), int64(base.Goroutines)),
		HeapAllocKiBPerSh: perShard(int64(scaled.HeapAlloc), int64(base.HeapAlloc)) / 1024.0,
		HeapInuseKiBPerSh: perShard(int64(scaled.HeapInuse), int64(base.HeapInuse)) / 1024.0,
		OffHeapKiBPerSh:   perShard(scaled.OffHeap, base.OffHeap) / 1024.0,
		RSSKiBPerSh:       perShard(scaled.RSSBytes, base.RSSBytes) / 1024.0,
	}
}

// TestScaleBaselineIdleCost implements the first half of Stage 0.1a:
// measures fixed per-shard idle Go heap bytes, off-heap bytes, RSS delta, and
// goroutines for Run, Idem, KV, and Queue shards.
func TestScaleBaselineIdleCost(t *testing.T) {
	if os.Getenv("STATESTORE_RUN_BENCH_TESTS") != "1" {
		t.Skip("set STATESTORE_RUN_BENCH_TESTS=1 to run Stage 0.1a idle shard cost baseline")
	}
	simDelta := 32
	diskDelta := 16
	if testing.Short() {
		simDelta = 8
		diskDelta = 4
	}
	if raw := os.Getenv("STATESTORE_IDLE_DELTA"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 2 {
			simDelta = v
			diskDelta = min(v, 16)
		}
	}

	kinds := []struct {
		kind ShardKind
		name string
	}{
		{ShardKindRun, "run"},
		{ShardKindIdem, "idem"},
		{ShardKindKV, "kv"},
		{ShardKindQueue, "queue"},
	}

	kindFilter := strings.TrimSpace(os.Getenv("STATESTORE_IDLE_KIND"))
	var rows []idleCostRow
	for _, k := range kinds {
		if kindFilter != "" && kindFilter != k.name {
			continue
		}
		rows = append(rows, measureIdleShardCost(t, k.kind, k.name, false, simDelta))
	}
	for _, k := range kinds {
		if kindFilter != "" && kindFilter != k.name {
			continue
		}
		rows = append(rows, measureIdleShardCost(t, k.kind, k.name, true, diskDelta))
	}

	var sb strings.Builder
	sb.WriteString("\n### Stage 0.1a Per-Shard Fixed Idle Cost\n")
	sb.WriteString("_Note: each node is measured in its own child process after `runtime.GC()` + `debug.FreeOSMemory()`.  RSS includes off-heap memory such as Pebble caches.  RSS counts only pages that were written, so an arena that is allocated but not yet written shows in HeapInuse or OffHeap and not in RSS._\n\n")
	sb.WriteString("| Mode | Kind | Delta Shards | Goroutines/Shard | HeapAlloc (KiB/Shard) | HeapInuse (KiB/Shard) | OffHeap (KiB/Shard) | RSS (KiB/Shard) |\n")
	sb.WriteString("|---|---|---:|---:|---:|---:|---:|---:|\n")
	for _, r := range rows {
		fmt.Fprintf(&sb, "| %s | %s | %d | %.2f | %.1f | %.1f | %.1f | %.1f |\n",
			r.Mode, r.Kind, r.DeltaShards,
			r.GoroutinesPerShd, r.HeapAllocKiBPerSh, r.HeapInuseKiBPerSh, r.OffHeapKiBPerSh, r.RSSKiBPerSh,
		)
	}
	t.Log(sb.String())
}

// ============================================================================
// Full-List Pass Tick Cost (16 / 256 / 4,096 shards, 1% active)
// ============================================================================

type fullListPassRow struct {
	TotalShards      int
	ActivePerKind    int
	MountTime        time.Duration
	Goroutines       int
	HeapAllocMiB     float64
	ReclaimSharedWAL time.Duration
	PersistKVCommits time.Duration
	KVSweepPass      time.Duration
	QueueLeaderPass  time.Duration
	QueueMaintPass   time.Duration
}

func parseScaleCounts(defaultCounts []int) []int {
	raw := strings.TrimSpace(os.Getenv("STATESTORE_SCALE_COUNTS"))
	if raw == "" {
		return defaultCounts
	}
	parts := strings.Split(raw, ",")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if v, err := strconv.Atoi(p); err == nil && v >= 4 {
			// Ensure divisible by 4 so each shard kind gets an equal slice.
			v = (v / 4) * 4
			if v >= 4 {
				out = append(out, v)
			}
		}
	}
	if len(out) == 0 {
		return defaultCounts
	}
	return out
}

func medianDuration(durs []time.Duration) time.Duration {
	if len(durs) == 0 {
		return 0
	}
	cp := make([]time.Duration, len(durs))
	copy(cp, durs)
	slices.Sort(cp)
	return cp[len(cp)/2]
}

func measureFullListPassesAtScale(tb testing.TB, totalShards int) fullListPassRow {
	tb.Helper()
	perKind := totalShards / 4
	activePerKind := max(1, perKind/100) // 1% active per kind, minimum 1

	h := newScaleNode(tb, scaleNodeConfig{
		numRun:                    perKind,
		numIdem:                   perKind,
		numKV:                     perKind,
		numQueue:                  perKind,
		diskMode:                  false,
		seed:                      500_000 + uint64(totalShards),
		queueFinalizePoolMaxBytes: queueengine.MinFinalizePoolMaxBytes,
	})
	defer h.close()

	ctx := context.Background()
	n := h.node

	// Collect active shard slices per kind (first activePerKind shards of each kind).
	var (
		activeRuns   []*mountedShard
		activeIdems  []*mountedShard
		activeKVs    []*mountedShard
		activeQueues []*mountedShard
	)
	n.mu.RLock()
	allShards := make([]*mountedShard, 0, len(n.replicas))
	for _, ms := range n.replicas {
		allShards = append(allShards, ms)
	}
	n.mu.RUnlock()
	slices.SortFunc(allShards, func(a, b *mountedShard) int {
		if a.shardID < b.shardID {
			return -1
		}
		if a.shardID > b.shardID {
			return 1
		}
		return 0
	})
	for _, ms := range allShards {
		switch ms.kind {
		case ShardKindRun:
			if len(activeRuns) < activePerKind {
				activeRuns = append(activeRuns, ms)
			}
		case ShardKindIdem:
			if len(activeIdems) < activePerKind {
				activeIdems = append(activeIdems, ms)
			}
		case ShardKindKV:
			if len(activeKVs) < activePerKind {
				activeKVs = append(activeKVs, ms)
			}
		case ShardKindQueue:
			if len(activeQueues) < activePerKind {
				activeQueues = append(activeQueues, ms)
			}
		}
	}

	stepPayload := bytes.Repeat([]byte("s"), 256)
	stepPayload[0], stepPayload[len(stepPayload)-1] = '"', '"'
	kvVal := bytes.Repeat([]byte("k"), 256)
	qPayload := bytes.Repeat([]byte("q"), 256)

	// Arm a FinalizeOnEmpty run and cancel its pointer so a finalize job is emitted.
	armAndCancelFOE := func(tbl *queueengine.Table, ptr stqueue.PointerKey, gid [16]byte, itemID string, nowMS int64) {
		res, err := tbl.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer:         ptr,
			GroupID:         gid,
			ItemID:          []byte(itemID),
			AtMS:            nowMS,
			Payload:         qPayload,
			FinalizeOnEmpty: true,
		})
		if err != nil {
			tb.Fatalf("FOE Enqueue(%s): %v", itemID, err)
		}
		cl, err := tbl.ClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   1,
			LeaseTTLMS: 5_000,
			ClientID:   "scale-foe",
		})
		if err != nil || len(cl.Items) != 1 || cl.Items[0].ItemIDHash != res.ItemIDHash {
			tb.Fatalf("FOE ClaimBatch(%s): err=%v len=%d", itemID, err, len(cl.Items))
		}
		if err := tbl.Requeue(ctx, stqueue.RequeueReq{
			ItemIDHash: res.ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
			NewAtMS:    nowMS + 30_000,
			ClientID:   "scale-foe",
		}); err != nil {
			tb.Fatalf("FOE Requeue(%s): %v", itemID, err)
		}
		if err := tbl.CancelPointer(ctx, ptr); err != nil {
			tb.Fatalf("FOE CancelPointer(%s): %v", itemID, err)
		}
	}

	queueScope := func(shardID uint32) stqueue.ScopePath {
		var scope stqueue.ScopePath
		scope.L1[0] = 1
		scope.L4[0] = byte(shardID & 0xff)
		return scope
	}

	// Pin the 1-slot finalize pool on each active queue shard with a sleeping
	// future finalize retry so subsequent FinalizeOnEmpty cancellations stage
	// into pendingFinalizes and exercise MaterializePendingFinalizes on every
	// runQueueLeaderPass tick.
	initNowMS := h.clk.NowMS()
	for i, ms := range activeQueues {
		tbl := ms.queue.Table()
		scope := queueScope(ms.shardID)
		pinPtr := stqueue.PointerKey{
			Scope:    scope,
			BucketID: uint64(ms.shardID),
			KeyHash:  uint64(ms.shardID) | (1 << 40),
		}
		var pinGID [16]byte
		binary.BigEndian.PutUint64(pinGID[:8], 0xF100_0000+uint64(ms.shardID))
		binary.BigEndian.PutUint64(pinGID[8:], uint64(i+1))
		armAndCancelFOE(tbl, pinPtr, pinGID, fmt.Sprintf("q-pin-foe-%d", ms.shardID), initNowMS)

		finPtr := stqueue.FinalizePointer(scope)
		cl, err := tbl.ClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:    finPtr,
			MaxItems:   1,
			LeaseTTLMS: 5_000,
			ClientID:   "scale-foe-pin",
		})
		if err != nil || len(cl.Items) != 1 {
			tb.Fatalf("claim pinned finalize job shard %d: err=%v len=%d", ms.shardID, err, len(cl.Items))
		}
		if err := tbl.Requeue(ctx, stqueue.RequeueReq{
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
			NewAtMS:    initNowMS + 3_600_000, // sleep 1h so anti-starvation slot activates for pending finalizes
			ClientID:   "scale-foe-pin",
		}); err != nil {
			tb.Fatalf("requeue pinned finalize job shard %d: %v", ms.shardID, err)
		}
	}

	var roundSeq uint64
	dirtyActiveShards := func() {
		roundSeq++
		nowMS := h.clk.NowMS()
		for i, ms := range activeRuns {
			id := makeLoadULID(uint64(nowMS), roundSeq*10_000+uint64(i+1))
			if _, err := ms.eng.CreateRecord(ctx, makeLoadCreateReq(id)); err != nil {
				tb.Fatalf("active run CreateRecord shard %d: %v", ms.shardID, err)
			}
			if _, err := ms.eng.AppendItem(ctx, record.AppendItemReq{
				ID:     id,
				ItemID: "s1",
				Data:   stepPayload,
			}); err != nil {
				tb.Fatalf("active run AppendItem shard %d: %v", ms.shardID, err)
			}
		}
		for i, ms := range activeIdems {
			id := makeLoadULID(uint64(nowMS), roundSeq*20_000+uint64(i+1))
			if _, _, err := ms.idem.Claim(ctx, "scale-acct", fmt.Sprintf("k-%d-%d", roundSeq, i), id, 0); err != nil {
				tb.Fatalf("active idem Claim shard %d: %v", ms.shardID, err)
			}
		}
		for i, ms := range activeKVs {
			var tenant [32]byte
			binary.BigEndian.PutUint64(tenant[:8], uint64(ms.shardID))
			k, err := kvstore.NewKey(tenant, kvstore.KindValue, "scale", fmt.Sprintf("k-%d-%d", roundSeq, i))
			if err != nil {
				tb.Fatalf("NewKey: %v", err)
			}
			if _, err := ms.kv.Table().Set(ctx, kvstore.SetReq{
				Key:   k,
				Value: kvVal,
				TTL:   time.Second,
			}); err != nil {
				tb.Fatalf("active kv Set shard %d: %v", ms.shardID, err)
			}
		}
		for i, ms := range activeQueues {
			tbl := ms.queue.Table()
			scope := queueScope(ms.shardID)
			ptr := stqueue.PointerKey{
				Scope:    scope,
				BucketID: uint64(ms.shardID),
				KeyHash:  uint64(ms.shardID),
			}
			var gid [16]byte
			binary.BigEndian.PutUint64(gid[8:], roundSeq*10_000+uint64(i+1))
			// Schedule >5s ahead (outside L0ImmediateHorizonMS) so the item enters
			// the L0 timing wheel and exercises PromoteDue on the measured tick.
			if _, err := tbl.Enqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				GroupID: gid,
				ItemID:  []byte(fmt.Sprintf("q-%d-%d", roundSeq, i)),
				AtMS:    nowMS + 10_000,
				Payload: qPayload,
			}); err != nil {
				tb.Fatalf("active queue Enqueue shard %d: %v", ms.shardID, err)
			}

			// Seed a pending finalization (staged because the 1-slot finalize pool
			// is pinned by the sleeping future finalize job).
			pendPtr := stqueue.PointerKey{
				Scope:    scope,
				BucketID: uint64(ms.shardID),
				KeyHash:  uint64(ms.shardID) | (2 << 40) | (roundSeq << 20),
			}
			var pendGID [16]byte
			binary.BigEndian.PutUint64(pendGID[:8], 0xF200_0000+uint64(ms.shardID))
			binary.BigEndian.PutUint64(pendGID[8:], roundSeq*10_000+uint64(i+1))
			armAndCancelFOE(tbl, pendPtr, pendGID, fmt.Sprintf("q-pend-foe-%d-%d", roundSeq, i), nowMS)
		}
	}

	sumActiveQueueWork := func() (l0Total, pendingFinTotal int64) {
		for _, ms := range activeQueues {
			st := ms.queue.Table().Stats()
			l0Total += st.L0ItemCount
			pendingFinTotal += st.PendingFinalizeCount
		}
		return l0Total, pendingFinTotal
	}

	cursors := make(map[uint32][]byte, perKind)
	initialized := make(map[uint32]bool, perKind)

	const numTicks = 5
	reclaimDurs := make([]time.Duration, 0, numTicks)
	persistDurs := make([]time.Duration, 0, numTicks)
	kvSweepDurs := make([]time.Duration, 0, numTicks)
	qLeaderDurs := make([]time.Duration, 0, numTicks)
	qMaintDurs := make([]time.Duration, 0, numTicks)

	// Warm-up round + numTicks measured rounds.
	for round := 0; round <= numTicks; round++ {
		dirtyActiveShards()
		h.clk.Advance(12 * time.Second) // expire short-TTL KV keys and make +10s L0 queue items due

		t0 := time.Now()
		if err := n.PersistKVCommitsNow(); err != nil {
			tb.Fatalf("PersistKVCommitsNow: %v", err)
		}
		dPersist := time.Since(t0)

		t1 := time.Now()
		n.sweepMountedKVShards(ctx, cursors, initialized)
		dSweep := time.Since(t1)

		l0Before, pendBefore := sumActiveQueueWork()
		if l0Before < int64(len(activeQueues)) {
			tb.Fatalf("round %d: expected >= %d L0 queue items before runQueueLeaderPass, got %d",
				round, len(activeQueues), l0Before)
		}
		if pendBefore < int64(len(activeQueues)) {
			tb.Fatalf("round %d: expected >= %d pending finalizations before runQueueLeaderPass, got %d",
				round, len(activeQueues), pendBefore)
		}

		t2 := time.Now()
		n.runQueueLeaderPass(ctx)
		dQLeader := time.Since(t2)

		l0After, pendAfter := sumActiveQueueWork()
		if l0After >= l0Before {
			tb.Fatalf("round %d: runQueueLeaderPass promoted 0 L0 items (before=%d after=%d)",
				round, l0Before, l0After)
		}
		if pendAfter >= pendBefore {
			tb.Fatalf("round %d: runQueueLeaderPass materialized 0 pending finalizations (before=%d after=%d)",
				round, pendBefore, pendAfter)
		}

		t3 := time.Now()
		n.runQueueMaintPass(ctx)
		dQMaint := time.Since(t3)

		t4 := time.Now()
		if _, err := n.ReclaimSharedWAL(); err != nil {
			tb.Fatalf("ReclaimSharedWAL: %v", err)
		}
		dReclaim := time.Since(t4)

		// Drain the due finalize jobs materialized by runQueueLeaderPass so the
		// sleeping pinned finalize job remains the sole occupant of the 1-slot pool
		// for the next round.
		for _, ms := range activeQueues {
			tbl := ms.queue.Table()
			finPtr := stqueue.FinalizePointer(queueScope(ms.shardID))
			cl, err := tbl.ClaimBatch(ctx, stqueue.ClaimBatchReq{
				Pointer:    finPtr,
				MaxItems:   4,
				LeaseTTLMS: 5_000,
				ClientID:   "scale-foe-drain",
			})
			if err != nil {
				tb.Fatalf("drain materialized finalize shard %d: %v", ms.shardID, err)
			}
			for _, it := range cl.Items {
				if err := tbl.AckLease(ctx, stqueue.AckLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					ClientID:   "scale-foe-drain",
				}); err != nil {
					tb.Fatalf("ack materialized finalize shard %d: %v", ms.shardID, err)
				}
			}
		}

		if round > 0 {
			persistDurs = append(persistDurs, dPersist)
			kvSweepDurs = append(kvSweepDurs, dSweep)
			qLeaderDurs = append(qLeaderDurs, dQLeader)
			qMaintDurs = append(qMaintDurs, dQMaint)
			reclaimDurs = append(reclaimDurs, dReclaim)
		}
	}

	goroutines, heapAlloc, _, _ := sampleRuntimeFootprint()
	return fullListPassRow{
		TotalShards:      totalShards,
		ActivePerKind:    activePerKind,
		MountTime:        h.mountDur,
		Goroutines:       goroutines,
		HeapAllocMiB:     float64(heapAlloc) / (1024.0 * 1024.0),
		ReclaimSharedWAL: medianDuration(reclaimDurs),
		PersistKVCommits: medianDuration(persistDurs),
		KVSweepPass:      medianDuration(kvSweepDurs),
		QueueLeaderPass:  medianDuration(qLeaderDurs),
		QueueMaintPass:   medianDuration(qMaintDurs),
	}
}

// TestScaleBaselineFullListPasses implements the Stage 0.1a full-list pass
// benchmark at 16, 256, and 4,096 shards (configurable via
// STATESTORE_SCALE_COUNTS; defaults to 16,256 for normal `go test` and 16,64
// under `-short` so CI machines stay within modest RAM budgets).
func TestScaleBaselineFullListPasses(t *testing.T) {
	if os.Getenv("STATESTORE_RUN_BENCH_TESTS") != "1" {
		t.Skip("set STATESTORE_RUN_BENCH_TESTS=1 to run Stage 0.1a full-list pass baseline")
	}
	defaultCounts := []int{16, 256}
	if testing.Short() {
		defaultCounts = []int{16, 64}
	}
	counts := parseScaleCounts(defaultCounts)

	rows := make([]fullListPassRow, 0, len(counts))
	for _, n := range counts {
		rows = append(rows, measureFullListPassesAtScale(t, n))
	}

	var sb strings.Builder
	sb.WriteString("\n### Stage 0.1a Full-List Pass Tick Cost (1% active shards per kind, median of 5 ticks)\n")
	sb.WriteString("| Total Shards | Active/Kind | Mount | Goroutines | Heap (MiB) | ReclaimSharedWAL | PersistKVCommitsNow | kvSweepLoop pass | runQueueLeaderPass | queueMaintLoop pass |\n")
	sb.WriteString("|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, r := range rows {
		fmt.Fprintf(&sb, "| %d | %d | %s | %d | %.1f | %s | %s | %s | %s | %s |\n",
			r.TotalShards, r.ActivePerKind, r.MountTime.Round(time.Millisecond),
			r.Goroutines, r.HeapAllocMiB,
			r.ReclaimSharedWAL.Round(time.Microsecond),
			r.PersistKVCommits.Round(time.Microsecond),
			r.KVSweepPass.Round(time.Microsecond),
			r.QueueLeaderPass.Round(time.Microsecond),
			r.QueueMaintPass.Round(time.Microsecond),
		)
	}
	t.Log(sb.String())
}

// ============================================================================
// Hot-Write ns/op & allocs/op Scaling Across Shard Counts (16 / 256 / 4,096)
// ============================================================================

// BenchmarkScaleHotWritePerShardCount measures single-shard hot-write ns/op and
// allocs/op through the full Node RPC dispatch path as total mounted shards per
// node scale from 16 to 256 to 4,096.
func BenchmarkScaleHotWritePerShardCount(b *testing.B) {
	defaultCounts := []int{16, 256}
	if testing.Short() {
		defaultCounts = []int{16, 64}
	}
	counts := parseScaleCounts(defaultCounts)

	stepPayload := bytes.Repeat([]byte("w"), 256)
	stepPayload[0], stepPayload[len(stepPayload)-1] = '"', '"'
	kvPayload := bytes.Repeat([]byte("v"), 256)
	qPayload := bytes.Repeat([]byte("q"), 256)

	for _, totalShards := range counts {
		b.Run(fmt.Sprintf("Shards_%d", totalShards), func(b *testing.B) {
			perKind := totalShards / 4
			h := newScaleNode(b, scaleNodeConfig{
				numRun:       perKind,
				numIdem:      perKind,
				numKV:        perKind,
				numQueue:     perKind,
				pureInMemory: true,
				seed:         900_000 + uint64(totalShards),
			})
			defer func() {
				b.StopTimer()
				h.close()
			}()

			ctx := context.Background()
			baseMS := uint64(h.clk.NowMS())

			var kvTenant [32]byte
			kvTenant[0] = 1
			kvKey, err := kvstore.NewKey(kvTenant, kvstore.KindValue, "scale", "hot-k")
			if err != nil {
				b.Fatalf("NewKey: %v", err)
			}

			var qPtr stqueue.PointerKey
			qPtr.Scope.L1[0] = 1
			qPtr.Scope.L4[0] = 1
			qPtr.BucketID = 1
			qPtr.KeyHash = 1

			var (
				runSeq  uint64 = 10
				qSeq    uint64 = 10
				idemSeq uint64 = 10
			)

			b.Run("Run_AppendItem", func(b *testing.B) {
				const stepsPerRun = 64
				stepIDs := make([]string, stepsPerRun)
				for i := range stepIDs {
					stepIDs[i] = fmt.Sprintf("s-%d", i)
				}
				// Each b.Run invocation starts on a fresh run and rotates every 64 steps.
				runSeq++
				curID := makeLoadULID(baseMS, runSeq)
				if _, err := h.client.CreateRecord(ctx, makeLoadCreateReq(curID)); err != nil {
					b.Fatalf("init CreateRecord: %v", err)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					idx := i & (stepsPerRun - 1)
					if idx == 0 && i > 0 {
						b.StopTimer()
						_ = h.client.DeleteRecord(ctx, record.DeleteRecordReq{ID: curID})
						runSeq++
						curID = makeLoadULID(baseMS, runSeq)
						if _, err := h.client.CreateRecord(ctx, makeLoadCreateReq(curID)); err != nil {
							b.Fatalf("rotate CreateRecord: %v", err)
						}
						b.StartTimer()
					}
					if _, err := h.client.AppendItem(ctx, record.AppendItemReq{
						ID:     curID,
						ItemID: stepIDs[idx],
						Data:   stepPayload,
					}); err != nil {
						b.Fatalf("AppendItem: %v", err)
					}
				}
				b.StopTimer()
				_ = h.client.DeleteRecord(ctx, record.DeleteRecordReq{ID: curID})
			})

			b.Run("KV_Set", func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if _, err := h.client.KVSet(ctx, kvstore.SetReq{
						Key:   kvKey,
						Value: kvPayload,
						TTL:   10 * time.Minute,
					}); err != nil {
						b.Fatalf("KVSet: %v", err)
					}
					if i&63 == 63 {
						b.StopTimer()
						_ = h.node.PersistKVCommitsNow()
						b.StartTimer()
					}
				}
				b.StopTimer()
				_ = h.node.PersistKVCommitsNow()
			})

			b.Run("Queue_Enqueue", func(b *testing.B) {
				var itemBuf [16]byte
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					qSeq++
					var gid [16]byte
					binary.BigEndian.PutUint64(gid[8:], qSeq)
					binary.BigEndian.PutUint64(itemBuf[8:], qSeq)
					if _, err := h.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
						Pointer: qPtr,
						GroupID: gid,
						ItemID:  itemBuf[:],
						AtMS:    h.clk.NowMS(),
						Payload: qPayload,
					}); err != nil {
						b.Fatalf("QueueEnqueue: %v", err)
					}
					if i&511 == 511 {
						b.StopTimer()
						for {
							cl, err := h.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
								Pointer:    qPtr,
								MaxItems:   64,
								LeaseTTLMS: 30_000,
								ClientID:   "drain",
							})
							if err != nil || len(cl.Items) == 0 {
								break
							}
							for _, it := range cl.Items {
								_ = h.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
									ItemIDHash: it.ItemIDHash,
									LeaseToken: it.LeaseToken,
									ClientID:   "drain",
								})
							}
						}
						b.StartTimer()
					}
				}
				b.StopTimer()
			})

			const idemPoolSize = 2048
			buildIdemPool := func(singleShard bool) ([]string, []ulid.ULID) {
				tbl := h.client.Table()
				var targetShardID uint32
				if singleShard {
					row, ok := tbl.RouteIdem("scale-acct", "hot-anchor")
					if !ok {
						b.Fatal("RouteIdem failed for hot-anchor")
					}
					targetShardID = row.ShardID
				}
				keys := make([]string, idemPoolSize)
				ids := make([]ulid.ULID, idemPoolSize)
				var buf [32]byte
				for i := 0; i < idemPoolSize; i++ {
					for {
						idemSeq++
						bKey := append(buf[:0], "i-"...)
						bKey = strconv.AppendUint(bKey, idemSeq, 10)
						k := string(bKey)
						if singleShard {
							row, ok := tbl.RouteIdem("scale-acct", k)
							if !ok || row.ShardID != targetShardID {
								continue
							}
						}
						keys[i] = k
						ids[i] = makeLoadULID(baseMS, 1_000_000+idemSeq)
						break
					}
				}
				return keys, ids
			}
			singleIdemKeys, singleIdemIDs := buildIdemPool(true)
			spreadIdemKeys, spreadIdemIDs := buildIdemPool(false)

			runIdemBench := func(b *testing.B, keys []string, ids []ulid.ULID) {
				// Advance SimClock past the 10ms pureInMemory KeyTTL so every
				// claim executes the full write path (never duplicate lookup).
				h.clk.Advance(20 * time.Millisecond)

				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					idx := i & (idemPoolSize - 1)
					if idx == 0 && i > 0 {
						b.StopTimer()
						// Expire the pool so subsequent claims execute the full write path
						// while keeping map size identical across 16 / 256 / 4,096 shards.
						h.clk.Advance(20 * time.Millisecond)
						b.StartTimer()
					}
					var claimResp IdemClaimResp
					k := keys[idx]
					rid := ids[idx]
					_, err := h.client.routeAndCall(
						ctx,
						h.client.routeIdemFunc("scale-acct", k),
						MsgIdemClaim,
						func(_ []byte, hdr ClientHeader) ([]byte, error) {
							return EncodeIdemClaimReq(IdemClaimReq{
								Header:    hdr,
								AccountID: "scale-acct",
								IdemKey:   k,
								RunID:     rid,
							}), nil
						},
						false,
						func(raw []byte) (error, error) {
							var decErr error
							claimResp, decErr = DecodeIdemClaimResp(raw)
							if decErr != nil {
								return nil, decErr
							}
							return DecodeWireError(claimResp.Err), nil
						},
					)
					if err != nil {
						b.Fatalf("IdemClaim: %v", err)
					}
					if claimResp.Status != IdemClaimCreated {
						b.Fatalf("IdemClaim status = %v, want IdemClaimCreated", claimResp.Status)
					}
				}
				b.StopTimer()
			}

			b.Run("Idem_Claim", func(b *testing.B) {
				runIdemBench(b, singleIdemKeys, singleIdemIDs)
			})
			b.Run("Idem_Claim_Spread", func(b *testing.B) {
				runIdemBench(b, spreadIdemKeys, spreadIdemIDs)
			})
		})
	}
}

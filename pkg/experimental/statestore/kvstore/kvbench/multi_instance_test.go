package kvbench

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
)

type instanceSnapshot struct {
	Phase        string  `json:"phase"`
	RSSMiB       float64 `json:"rss_mib"`
	MaxRSSMiB    float64 `json:"max_rss_mib"`
	HeapAllocMiB float64 `json:"heap_alloc_mib"`
	HeapInuseMiB float64 `json:"heap_inuse_mib"`
	HeapSysMiB   float64 `json:"heap_sys_mib"`
	CacheSizeMiB float64 `json:"cache_size_mib"`
	CacheCount   int64   `json:"cache_count"`
	CacheHits    int64   `json:"cache_hits"`
	CacheMisses  int64   `json:"cache_misses"`
	HitRatePct   float64 `json:"hit_rate_pct"`
	OpenFDs      int     `json:"open_fds"`
	Goroutines   int     `json:"goroutines"`
	IdleCPUMs    float64 `json:"idle_cpu_ms"`
}

type multiInstanceResult struct {
	Shards      int                `json:"shards"`
	MemTableMiB int                `json:"memtable_mib"`
	CacheMiB    int                `json:"cache_mib"`
	WarmFull    bool               `json:"warm_full"`
	Snapshots   []instanceSnapshot `json:"snapshots"`
}

func raiseNoFileLimit(minSoft uint64) {
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		return
	}
	if lim.Cur >= minSoft {
		return
	}
	target := minSoft
	if lim.Max > 0 && target > lim.Max {
		target = lim.Max
	}
	lim.Cur = target
	_ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim)
}

func countOpenFDs() int {
	for _, dir := range []string{"/dev/fd", "/proc/self/fd"} {
		entries, err := os.ReadDir(dir)
		if err == nil {
			// Subtract 1 for the directory handle opened by os.ReadDir itself.
			if len(entries) > 0 {
				return len(entries) - 1
			}
			return 0
		}
	}
	return -1
}

func currentRSSMiB() float64 {
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return 0
	}
	kb, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		return 0
	}
	return kb / 1024.0
}

func maxRSSMiB() float64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return float64(ru.Maxrss) / (1024.0 * 1024.0)
	}
	return float64(ru.Maxrss) / 1024.0
}

func procCPUTime() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	u := time.Duration(ru.Utime.Sec)*time.Second + time.Duration(ru.Utime.Usec)*time.Microsecond
	s := time.Duration(ru.Stime.Sec)*time.Second + time.Duration(ru.Stime.Usec)*time.Microsecond
	return u + s
}

func measureIdleCPU(d time.Duration) float64 {
	before := procCPUTime()
	time.Sleep(d)
	after := procCPUTime()
	return float64(after-before) / float64(time.Millisecond)
}

func captureSnapshot(phase string, cache *pebble.Cache, measureCPU time.Duration) instanceSnapshot {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	cm := cache.Metrics()
	var hitRate float64
	if total := cm.Hits + cm.Misses; total > 0 {
		hitRate = 100.0 * float64(cm.Hits) / float64(total)
	}
	var idleCPU float64
	if measureCPU > 0 {
		idleCPU = measureIdleCPU(measureCPU)
	}
	return instanceSnapshot{
		Phase:        phase,
		RSSMiB:       currentRSSMiB(),
		MaxRSSMiB:    maxRSSMiB(),
		HeapAllocMiB: float64(ms.HeapAlloc) / (1024.0 * 1024.0),
		HeapInuseMiB: float64(ms.HeapInuse) / (1024.0 * 1024.0),
		HeapSysMiB:   float64(ms.HeapSys) / (1024.0 * 1024.0),
		CacheSizeMiB: float64(cm.Size) / (1024.0 * 1024.0),
		CacheCount:   cm.Count,
		CacheHits:    cm.Hits,
		CacheMisses:  cm.Misses,
		HitRatePct:   hitRate,
		OpenFDs:      countOpenFDs(),
		Goroutines:   runtime.NumGoroutine(),
		IdleCPUMs:    idleCPU,
	}
}

func runMultiInstanceScenario(t *testing.T, shards, memTableMiB, cacheMiB int, warmFull bool, idleDur time.Duration) multiInstanceResult {
	t.Helper()
	raiseNoFileLimit(16384)

	res := multiInstanceResult{
		Shards:      shards,
		MemTableMiB: memTableMiB,
		CacheMiB:    cacheMiB,
		WarmFull:    warmFull,
	}

	rootDir := t.TempDir()
	cache := pebble.NewCache(int64(cacheMiB) << 20)
	defer cache.Unref()

	engines := make([]*kvpebble.Engine, shards)
	defer func() {
		for _, e := range engines {
			if e != nil {
				_ = e.Close()
			}
		}
	}()

	for i := 0; i < shards; i++ {
		dir := filepath.Join(rootDir, fmt.Sprintf("shard-%04d", i))
		e, err := kvpebble.Open(kvpebble.Options{
			Dir:           dir,
			Cache:         cache,
			MemTableBytes: uint64(memTableMiB) << 20,
		})
		if err != nil {
			t.Fatalf("open shard %d: %v", i, err)
		}
		engines[i] = e
	}

	// State 1: Idle (just opened, 0 writes).
	res.Snapshots = append(res.Snapshots, captureSnapshot("idle", cache, idleDur))

	// Build 100 keys x 2 KiB per shard.
	const keysPerShard = 100
	const valSize = 2 << 10
	pool := NewPayloadPool(42, valSize)
	shardKeys := make([][]kvstore.Key, shards)
	for s := 0; s < shards; s++ {
		keys := make([]kvstore.Key, keysPerShard)
		var tenant [32]byte
		binary.BigEndian.PutUint64(tenant[:8], uint64(s+1))
		for k := 0; k < keysPerShard; k++ {
			key, err := kvstore.NewKey(tenant, kvstore.KindValue, "loops", fmt.Sprintf("k-%06d", k))
			if err != nil {
				t.Fatalf("NewKey: %v", err)
			}
			keys[k] = key
		}
		shardKeys[s] = keys
	}

	// State 2: Light active writes (100 x 2 KiB per shard, unflushed).
	muts := make([]kvengine.Mutation, 10)
	for s, e := range engines {
		lsn := e.AppliedLSN()
		for b := 0; b < keysPerShard; b += len(muts) {
			for j := range muts {
				idx := b + j
				muts[j] = kvengine.Mutation{
					Op:  kvengine.OpPut,
					Key: shardKeys[s][idx],
					Meta: kvstore.Meta{
						Version:  1,
						ValueLen: valSize,
					},
					Value: pool.Slice(valSize, uint64(s*1000+idx)),
				}
			}
			lsn++
			if err := e.Apply(muts, lsn); err != nil {
				t.Fatalf("shard %d apply: %v", s, err)
			}
		}
	}
	res.Snapshots = append(res.Snapshots, captureSnapshot("light_unflushed", cache, 0))

	// State 3: Steady flushed state (flush all shards, wait 500ms, then read
	// back all SST keys twice to probe effective shared block cache capacity).
	for s, e := range engines {
		if _, err := e.Flush(); err != nil {
			t.Fatalf("shard %d flush: %v", s, err)
		}
	}
	if idleDur > 0 {
		time.Sleep(500 * time.Millisecond)
	}

	// Probe block cache with two full read passes across all shards.
	for pass := 0; pass < 2; pass++ {
		before := cache.Metrics()
		for s, e := range engines {
			for _, k := range shardKeys[s] {
				_, pin, ok, err := e.Get(k)
				if err != nil || !ok {
					t.Fatalf("shard %d get: ok=%v err=%v", s, ok, err)
				}
				pin.Release()
			}
		}
		if pass == 1 {
			after := cache.Metrics()
			snap := captureSnapshot("steady_flushed", cache, idleDur)
			// Report Pass-2 incremental cache hit rate so first-pass cold misses
			// do not obscure whether the shared cache held the working set.
			dHits := after.Hits - before.Hits
			dMiss := after.Misses - before.Misses
			snap.CacheHits = dHits
			snap.CacheMisses = dMiss
			if dHits+dMiss > 0 {
				snap.HitRatePct = 100.0 * float64(dHits) / float64(dHits+dMiss)
			}
			res.Snapshots = append(res.Snapshots, snap)
		}
	}

	if warmFull {
		// State 4: Warmed steady-state memtables. Grow each shard's memtable
		// up to full MemTableBytes (by writing batches sized at MemTableBytes/4
		// so Pebble doubles nextSize to MemTableBytes and stashes one recycled
		// memtable on Flush), then probe shared block cache again.
		chunkSize := (memTableMiB << 20) / 4
		if chunkSize > kvstore.MaxValueBytes {
			chunkSize = kvstore.MaxValueBytes
		}
		if chunkSize < 256<<10 {
			chunkSize = 256 << 10
		}
		warmPool := NewPayloadPool(1337, chunkSize)
		// Enough small-batch writes to force Pebble's doubling ramp from 512 KiB
		// up to full MemTableBytes, followed by Flush so both active and recycled
		// memtables are at full MemTableBytes.
		batchKeys := (memTableMiB<<20)/chunkSize + 2
		if batchKeys < 4 {
			batchKeys = 4
		}
		for s, e := range engines {
			var tenant [32]byte
			binary.BigEndian.PutUint64(tenant[:8], uint64(s+10000))
			lsn := e.AppliedLSN()
			// Ramp up memtable size by writing chunkSize mutations (each under
			// largeBatchThreshold = MemTableBytes/2 so Pebble inserts into the
			// memtable and doubles nextSize up to MemTableBytes).
			for i := 0; i < batchKeys; i++ {
				k, err := kvstore.NewKey(tenant, kvstore.KindValue, "warm", fmt.Sprintf("w-%04d", i))
				if err != nil {
					t.Fatalf("warm NewKey: %v", err)
				}
				lsn++
				if err := e.Apply([]kvengine.Mutation{{
					Op:  kvengine.OpPut,
					Key: k,
					Meta: kvstore.Meta{
						Version:  1,
						ValueLen: uint32(chunkSize),
					},
					Value: warmPool.Slice(chunkSize, uint64(s*100+i)),
				}}, lsn); err != nil {
					t.Fatalf("shard %d warm apply %d: %v", s, i, err)
				}
			}
			if _, err := e.Flush(); err != nil {
				t.Fatalf("shard %d warm flush: %v", s, err)
			}
		}
		if idleDur > 0 {
			time.Sleep(500 * time.Millisecond)
		}
		// Re-probe block cache hit rate on the 100 x 2 KiB keys per shard.
		for pass := 0; pass < 2; pass++ {
			before := cache.Metrics()
			for s, e := range engines {
				for _, k := range shardKeys[s] {
					_, pin, ok, err := e.Get(k)
					if err != nil || !ok {
						t.Fatalf("shard %d warm get: ok=%v err=%v", s, ok, err)
					}
					pin.Release()
				}
			}
			if pass == 1 {
				after := cache.Metrics()
				snap := captureSnapshot("warmed_full_mt", cache, idleDur)
				dHits := after.Hits - before.Hits
				dMiss := after.Misses - before.Misses
				snap.CacheHits = dHits
				snap.CacheMisses = dMiss
				if dHits+dMiss > 0 {
					snap.HitRatePct = 100.0 * float64(dHits) / float64(dHits+dMiss)
				}
				res.Snapshots = append(res.Snapshots, snap)
			}
		}
	}

	return res
}

// TestMultiInstanceSmoke exercises the multi-instance measurement harness on a
// tiny 4-shard configuration so default `go test -race` covers it quickly.
func TestMultiInstanceSmoke(t *testing.T) {
	res := runMultiInstanceScenario(t, 4, 2, 16, false, 0)
	if len(res.Snapshots) != 3 {
		t.Fatalf("expected 3 snapshots, got %d", len(res.Snapshots))
	}
	if res.Snapshots[2].HitRatePct < 90.0 {
		t.Fatalf("expected >=90%% cache hit rate on tiny 4-shard smoke test, got %.1f%%", res.Snapshots[2].HitRatePct)
	}
}

// TestMeasureMultiInstanceSubproc is invoked as an isolated child process by
// TestMeasureMultiInstancePebble so RSS, HeapSys, FDs, and goroutines are
// uncontaminated by earlier matrix rows.
func TestMeasureMultiInstanceSubproc(t *testing.T) {
	if os.Getenv("KVBENCH_MULTI_SUBPROC") != "1" {
		t.Skip("subprocess helper for TestMeasureMultiInstancePebble")
	}
	shards, err := strconv.Atoi(os.Getenv("KVBENCH_SHARDS"))
	if err != nil {
		t.Fatalf("parse KVBENCH_SHARDS: %v", err)
	}
	mtMiB, err := strconv.Atoi(os.Getenv("KVBENCH_MT_MIB"))
	if err != nil {
		t.Fatalf("parse KVBENCH_MT_MIB: %v", err)
	}
	cacheMiB, err := strconv.Atoi(os.Getenv("KVBENCH_CACHE_MIB"))
	if err != nil {
		t.Fatalf("parse KVBENCH_CACHE_MIB: %v", err)
	}
	warmFull := os.Getenv("KVBENCH_WARM_FULL") == "1"

	res := runMultiInstanceScenario(t, shards, mtMiB, cacheMiB, warmFull, time.Second)
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	fmt.Printf("KVBENCH_RESULT=%s\n", raw)
}

// TestMeasureMultiInstancePebble runs the empirical multi-instance Pebble
// matrix for 16, 64, and 256 kvpebble.Engine instances sharing one pebble.Cache.
//
// Run under CGO_ENABLED=0 to match release builds:
//
//	CGO_ENABLED=0 go test -v -timeout 15m -run TestMeasureMultiInstancePebble ./pkg/statestore/kvstore/kvbench/
func TestMeasureMultiInstancePebble(t *testing.T) {
	requireExplicitRun(t, "TestMeasureMultiInstancePebble")

	type matrixCase struct {
		shards   int
		mtMiB    int
		cacheMiB int
		warmFull bool
	}

	cases := []matrixCase{
		// Core matrix: 16, 64, 256 shards x (64 MiB, 20 MiB memtable) x (512 MiB, 1 GiB cache).
		// Warmed full memtables are included for 16 shards (all configs) and
		// 64 shards at 20 MiB to demonstrate exact Cache.Reserve starvation
		// without exceeding reasonable laptop RAM.
		{shards: 16, mtMiB: 64, cacheMiB: 512, warmFull: true},
		{shards: 16, mtMiB: 64, cacheMiB: 1024, warmFull: true},
		{shards: 16, mtMiB: 20, cacheMiB: 512, warmFull: true},
		{shards: 16, mtMiB: 20, cacheMiB: 1024, warmFull: true},
		{shards: 16, mtMiB: 32, cacheMiB: 1024, warmFull: true},

		{shards: 64, mtMiB: 64, cacheMiB: 512, warmFull: false},
		{shards: 64, mtMiB: 64, cacheMiB: 1024, warmFull: false},
		{shards: 64, mtMiB: 20, cacheMiB: 512, warmFull: true},
		{shards: 64, mtMiB: 20, cacheMiB: 1024, warmFull: true},

		{shards: 256, mtMiB: 64, cacheMiB: 512, warmFull: false},
		{shards: 256, mtMiB: 64, cacheMiB: 1024, warmFull: false},
		{shards: 256, mtMiB: 20, cacheMiB: 512, warmFull: false},
		{shards: 256, mtMiB: 20, cacheMiB: 1024, warmFull: false},
	}

	var results []multiInstanceResult
	for _, tc := range cases {
		name := fmt.Sprintf("N=%d/MT=%dMiB/Cache=%dMiB", tc.shards, tc.mtMiB, tc.cacheMiB)
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestMeasureMultiInstanceSubproc$")
			warmVal := "0"
			if tc.warmFull {
				warmVal = "1"
			}
			cmd.Env = append(os.Environ(),
				"KVBENCH_MULTI_SUBPROC=1",
				fmt.Sprintf("KVBENCH_SHARDS=%d", tc.shards),
				fmt.Sprintf("KVBENCH_MT_MIB=%d", tc.mtMiB),
				fmt.Sprintf("KVBENCH_CACHE_MIB=%d", tc.cacheMiB),
				"KVBENCH_WARM_FULL="+warmVal,
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("subproc %s failed: %v\n%s", name, err, out)
			}
			var parsed multiInstanceResult
			found := false
			for _, line := range strings.Split(string(out), "\n") {
				if strings.HasPrefix(line, "KVBENCH_RESULT=") {
					payload := strings.TrimPrefix(line, "KVBENCH_RESULT=")
					if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
						t.Fatalf("unmarshal %s: %v", name, err)
					}
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("missing KVBENCH_RESULT in output:\n%s", out)
			}
			results = append(results, parsed)
		})
	}

	var sb strings.Builder
	sb.WriteString("\n### Multi-Instance Pebble Measurement Table\n")
	sb.WriteString("| N | MT (MiB) | Cache (MiB) | Phase | RSS (MiB) | HeapAlloc (MiB) | HeapInuse (MiB) | HeapSys (MiB) | CacheSize (MiB) | HitRate | FDs | Goroutines | IdleCPU (ms/s) |\n")
	sb.WriteString("|---:|---:|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, r := range results {
		for _, s := range r.Snapshots {
			fmt.Fprintf(&sb,
				"| %d | %d | %d | %s | %.1f | %.1f | %.1f | %.1f | %.2f | %.1f%% | %d | %d | %.2f |\n",
				r.Shards, r.MemTableMiB, r.CacheMiB, s.Phase,
				s.RSSMiB, s.HeapAllocMiB, s.HeapInuseMiB, s.HeapSysMiB,
				s.CacheSizeMiB, s.HitRatePct, s.OpenFDs, s.Goroutines, s.IdleCPUMs,
			)
		}
	}
	t.Log(sb.String())
}

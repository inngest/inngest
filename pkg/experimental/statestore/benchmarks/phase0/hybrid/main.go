package main

import (
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/benchmarks/phase0/hybrid/point"
)

type stamp struct {
	t   time.Time
	cpu float64
}

func usage() (float64, int64) {
	var u syscall.Rusage
	check(syscall.Getrusage(syscall.RUSAGE_SELF, &u))
	rss := u.Maxrss
	if runtime.GOOS == "linux" {
		rss *= 1024
	}
	return float64(u.Utime.Nano()+u.Stime.Nano()) / 1e9, rss
}
func start() stamp { cpu, _ := usage(); return stamp{time.Now(), cpu} }
func (m stamp) report(name string, count int, written uint64) {
	elapsed := time.Since(m.t).Seconds()
	cpu, rss := usage()
	fmt.Printf("phase=%s elapsed_s=%.5f cpu_s=%.5f n=%d ops_per_s=%.0f written_bytes=%d peak_rss_mib=%.1f\n", name, elapsed, cpu-m.cpu, count, float64(count)/elapsed, written, float64(rss)/(1<<20))
}

type suite struct {
	n       int
	samples int
	window  int
	forced  []byte
	ids     []int
}

func workload(dir string, n, samples, window int) suite {
	forced, err := os.ReadFile(filepath.Join(dir, "forced.bin"))
	check(err)
	if len(forced) != samples*16 {
		panic("bad forced list")
	}
	rng := rand.New(rand.NewPCG(234, 456))
	ids := make([]int, samples)
	for i := range ids {
		ids[i] = rng.IntN(n)
	}
	return suite{n, samples, window, forced, ids}
}

func (w suite) query(s *store, phase, kind string, changed bool) {
	p := probe{buffer: make([]byte, w.window)}
	latency := make([]int64, w.samples)
	m := start()
	for j := range latency {
		var k key
		var expected uint64
		switch kind {
		case "miss":
			k = item(w.n + j)
		case "forced":
			k = key(w.forced[j*16:])
		case "hit":
			i := w.ids[j]
			k = item(i)
			expected = reference(i)
			if changed {
				expected = updated(i)
			}
		case "updates":
			i := (w.ids[j] / 100) * 100
			k = item(i)
			expected = updated(i)
		}
		t := time.Now()
		got := s.lookup(k, &p)
		latency[j] = time.Since(t).Nanoseconds()
		if got != expected {
			panic(fmt.Sprintf("%s %s key=%x got=%d want=%d", phase, kind, k, got, expected))
		}
	}
	if kind == "forced" && p.passes != w.samples {
		panic("missing forced positive")
	}
	m.report(phase+"_"+kind, w.samples, 0)
	slices.Sort(latency)
	fmt.Printf("window_bytes=%d p50_ns=%d p99_ns=%d p999_ns=%d passes=%d fallbacks=%d preads=%d read_bytes=%d\n", w.window, latency[(w.samples-1)/2], latency[(w.samples*99-1)/100], latency[(w.samples*999-1)/1000], p.passes, p.fallback, p.reads, p.bytes)
}
func (w suite) all(s *store, phase string, changed bool) {
	for _, kind := range []string{"miss", "hit", "forced"} {
		w.query(s, phase, kind, changed)
	}
	if changed {
		w.query(s, phase, "updates", changed)
	}
}

func (w suite) merge(s *store, interrupt bool) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.query(s, "during_merge", "hit", true)
		w.query(s, "during_merge", "updates", true)
	}()
	mode := "full_merge"
	if interrupt {
		mode = "interrupted_merge"
	}
	m := start()
	var written uint64
	for p := range bucketCount {
		stop := interrupt && p == bucketCount/2
		written += s.mergeBucket(p, !stop)
		if stop {
			break
		}
	}
	if !interrupt {
		s.finish()
	}
	m.report(mode, (w.n+99)/100, written)
	<-done
}

func main() {
	dir := flag.String("dir", "", "scratch directory")
	n := flag.Int("items", 100_000_000, "number of unique keys")
	count := flag.Int("samples", 100000, "lookups per operation")
	window := flag.Int("window", 32<<10, "bytes per interpolation read")
	action := flag.String("phase", "", "build, forced, update, resume, verify, lookup, or tiers")
	flag.Parse()
	if *action == "tiers" {
		runTiers(point.New(*n, *count))
		return
	}
	if *dir == "" || *n < 1 || *n > deltaCap*100 || *count < 1 || *window < rowBytes {
		panic("bad arguments")
	}
	fmt.Printf("action=%s items=%d samples=%d buckets=%d row_bytes=%d max_delta=%d window_bytes=%d\n", *action, *n, *count, bucketCount, rowBytes, deltaCap, *window)
	m := start()
	switch *action {
	case "build":
		build(*dir, *n)
		m.report("build", *n, uint64(*n)*rowBytes*2)
		return
	case "forced":
		export(filepath.Join(*dir, "forced.bin"), *n, *count)
		return
	}
	s := openStore(*dir, *n)
	defer s.close()
	m.report("open", *n, 0)
	w := workload(*dir, *n, *count, *window)
	switch *action {
	case "update":
		w.all(s, "base", false)
		m = start()
		s.update(*n)
		m.report("delta", s.deltaSize, uint64(s.deltaSize)*rowBytes)
		w.all(s, "delta", true)
		w.merge(s, true)
	case "resume":
		s.verify(*n, true)
		w.merge(s, false)
	case "verify":
		if s.deltaSize != 0 {
			panic("unexpected overlay after restart")
		}
		s.verify(*n, false)
		w.all(s, "final", true)
	case "lookup":
		w.all(s, "base", false)
	default:
		panic("bad phase")
	}
	fmt.Println("Errors=0 VIOL=0")
}

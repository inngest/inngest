package main

import (
	"flag"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
)

var (
	liveN        = flag.Int("live-items", 10000, "scheduling jobs")
	liveRate     = flag.Int("live-rate", 100000, "offered inserts per second")
	liveSegments = flag.Int("live-segments", 1, "segments per sorted SST or zero for 512 item batches")
)

type claimSample struct {
	service, scheduled time.Duration
	simultaneous       bool
}

func waitUntil(when time.Time) {
	if d := time.Until(when); d > 0 {
		time.Sleep(d)
	}
}

// the two lookups must see the same row that the producer published.
// deleting both keys keeps compaction active through the last claim.
func claimRows(db *pebble.DB, lo, hi int) {
	batch := db.NewBatch()
	for i := lo; i < hi; i++ {
		entries(row{item(i), reference(i)}, func(k, v []byte) {
			lookup(db, k, v, true)
			check(batch.Delete(k, nil))
		}, true)
	}
	check(batch.Commit(pebble.NoSync))
	check(batch.Close())
}

func TestLiveSchedule(t *testing.T) {
	n, rate, segments := *liveN, *liveRate, *liveSegments
	if n < 64 || rate < 1 || segments < 0 || segments > 128 {
		t.Fatal("invalid parameters")
	}
	dir := t.TempDir()
	var stallCount, stallNS, beginNS atomic.Int64
	start := time.Now()
	db := openWithListener(dir, &pebble.EventListener{
		WriteStallBegin: func(pebble.WriteStallBeginInfo) { beginNS.Store(time.Since(start).Nanoseconds()); stallCount.Add(1) },
		WriteStallEnd:   func() { stallNS.Add(time.Since(start).Nanoseconds() - beginNS.Load()) },
	})
	defer func() { check(db.Close()) }()
	cpu, _ := usage()
	stats := &tracker{start: time.Now(), cpu: cpu}
	chunk := segments * segmentItems
	if chunk == 0 {
		chunk = 512
	}
	buf := make([]row, min(n, chunk))
	const batch = 32
	workers := 8
	samples := make([]claimSample, (n+batch-1)/batch)
	var published, done atomic.Int64
	var wg sync.WaitGroup
	at := func(i int) time.Time { return stats.start.Add(time.Duration(i) * time.Second / time.Duration(rate)) }
	// every mode gets the same initial backlog.  late publication or a busy
	// consumer increases the scheduled latency even when service is fast.
	lead := min(n/3, 128*segmentItems)
	for w := range workers {
		wg.Go(func() {
			for j := w; j < len(samples); j += workers {
				lo := j * batch
				hi := min(n, lo+batch)
				deadline := at(hi + lead)
				waitUntil(deadline)
				for published.Load() < int64(hi) {
					time.Sleep(100 * time.Microsecond)
				}
				t0 := time.Now()
				concurrent := published.Load() < int64(n)
				claimRows(db, lo, hi)
				now := time.Now()
				samples[j] = claimSample{now.Sub(t0), now.Sub(deadline), concurrent}
				done.Add(int64(hi - lo))
			}
		})
	}
	finished := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-finished:
				return
			case <-tick.C:
				m := stats.sample(db)
				fmt.Printf("tick_ms=%d published=%d claimed=%d debt_B=%d l0=%d stalls=%d\n", time.Since(stats.start).Milliseconds(), published.Load(), done.Load(), m.Compact.EstimatedDebt, m.Levels[0].Sublevels, stallCount.Load())
			}
		}
	}()
	var maxLag time.Duration
	for lo := 0; lo < n; lo += chunk {
		hi := min(lo+chunk, n)
		rows := buf[:hi-lo]
		for i := range rows {
			rows[i] = row{item(lo + i), reference(lo + i)}
		}
		waitUntil(at(hi))
		if segments == 0 {
			b := db.NewBatch()
			for _, r := range rows {
				entries(r, func(k, v []byte) { check(b.Set(k, v, nil)) }, true)
			}
			check(b.Commit(pebble.NoSync))
			check(b.Close())
		} else {
			ingest(db, filepath.Join(dir, "live.sst"), rows, true)
		}
		maxLag = max(maxLag, time.Since(at(hi)))
		published.Store(int64(hi))
	}
	ingestTime := time.Since(stats.start)
	atLastWrite := db.Metrics().Compact.EstimatedDebt
	wg.Wait()
	drain := time.Since(stats.start)
	close(finished)
	<-stopped
	if done.Load() != int64(n) {
		t.Fatal("missing claims")
	}
	stats.report(db, "drained", n, 56*n)
	check(db.Flush())
	settle(db, stats)
	stats.report(db, "settled", n, 56*n)
	it, err := db.NewIter(nil)
	check(err)
	if it.First() {
		t.Fatal("residual scheduling keys")
	}
	check(it.Error())
	check(it.Close())
	for _, during := range []bool{true, false} {
		var durations, lags []time.Duration
		for _, r := range samples {
			if r.simultaneous == during {
				durations = append(durations, r.service)
				lags = append(lags, r.scheduled)
			}
		}
		if len(durations) == 0 {
			continue
		}
		slices.Sort(durations)
		slices.Sort(lags)
		p := (len(durations)*99 - 1) / 100
		fmt.Printf("overlap=%t batches=%d claim_p50_us=%d claim_p99_us=%d scheduled_p99_us=%d\n", during, len(durations), durations[len(durations)/2].Microseconds(), durations[p].Microseconds(), lags[p].Microseconds())
	}
	fmt.Printf("live_items=%d segments=%d offered=%d ingest_s=%.3f drain_s=%.3f publish_max_lag_ms=%.2f last_write_debt_B=%d stalls=%d stall_ms=%.2f verified=%d errors=0\n", n, segments, rate, ingestTime.Seconds(), drain.Seconds(), float64(maxLag)/1e6, atLastWrite, stallCount.Load(), float64(stallNS.Load())/1e6, done.Load())
}

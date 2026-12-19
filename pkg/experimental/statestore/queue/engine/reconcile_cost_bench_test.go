package engine

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// these benchmarks measure the reconcile pass of the run tracker on one
// table with 10k FinalizeOnEmpty runs.  every iteration makes 1k false counts
// and runs passes with the default ReconcileOptions until all of them are
// repaired.

const (
	rcbRuns      = 10_000
	rcbScopes    = 64
	rcbEvery     = 10
	rcbFalse     = rcbRuns / rcbEvery
	rcbMaxPasses = 1_000
)

type rcbRun struct {
	id       [16]byte
	startPtr queue.PointerKey
	stepPtr  queue.PointerKey
	step     queue.ItemKey
}

type rcbTable struct {
	tb   testing.TB
	tbl  *Table
	clk  *sim.SimClock
	cold *coldqueue.ODirectFIFOWheelStore
	runs []rcbRun
	seq  atomic.Uint64
}

// newRcbTable opens a table on a LocalLog with a cold store and a Pebble cold
// index in memory.  it starts rcbRuns runs.  each run has a leased Start job,
// so no run finalizes.  with steps, each run also has one step job.  with
// spill, the step jobs move to cold storage.
func newRcbTable(tb testing.TB, steps, spill bool) *rcbTable {
	tb.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	coldFS := sim.NewSimFS(sim.NewRand(7171))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	cold, err := coldqueue.Open(coldqueue.Options{
		FS:     coldFS,
		Clock:  clk,
		SyncIO: true,
	})
	if err != nil {
		tb.Fatalf("coldqueue.Open: %v", err)
	}
	tb.Cleanup(func() { _ = cold.Close() })
	idx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
		Dir:           "/rcb-idx",
		FS:            vfs.NewMem(),
		MemTableBytes: 4 << 20,
	})
	if err != nil {
		tb.Fatalf("OpenPebbleColdIndex: %v", err)
	}
	tb.Cleanup(func() { _ = idx.Close() })
	opts := TableOptions{
		VShard:    1,
		Log:       NewLocalLog(),
		Clock:     clk,
		Cold:      cold,
		ColdIndex: idx,
	}
	if spill {
		opts.MaxKHot = 2
		opts.MinKHot = 1
	}
	log := opts.Log.(*LocalLog)
	tbl, err := NewTable(opts)
	if err != nil {
		tb.Fatalf("NewTable: %v", err)
	}
	log.BindTable(tbl)
	tb.Cleanup(func() { _ = tbl.Close() })

	h := &rcbTable{
		tb:   tb,
		tbl:  tbl,
		clk:  clk,
		cold: cold,
		runs: make([]rcbRun, rcbRuns),
	}
	now := clk.NowMS()
	for i := range h.runs {
		sc := makeFullScope(500, 1, 1, uint64(1000+i%rcbScopes))
		h.runs[i] = rcbRun{
			id:       makeGroupIDWithTS(now, uint64(1_000_000+i)),
			startPtr: makeRunTestPtr(sc, 1),
			stepPtr:  makeRunTestPtr(sc, 2),
		}
		if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer:         h.runs[i].startPtr,
			ItemID:          []byte(fmt.Sprintf("rcb-start-%d", i)),
			GroupID:         h.runs[i].id,
			AtMS:            now,
			Payload:         []byte("start"),
			FinalizeOnEmpty: true,
		}); err != nil {
			tb.Fatalf("Enqueue start %d: %v", i, err)
		}
	}
	leased := 0
	for s := 0; s < rcbScopes; s++ {
		ptr := h.runs[s].startPtr
		for {
			cl, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:     ptr,
				MaxItems:    256,
				Provisional: true,
				LeaseTTLMS:  2000,
				ClientID:    "rcb",
			})
			if err != nil {
				tb.Fatalf("ClaimBatch start: %v", err)
			}
			if len(cl.Items) == 0 {
				break
			}
			for _, it := range cl.Items {
				if err := tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
					ItemIDHash: it.ItemIDHash,
					LeaseToken: it.LeaseToken,
					LeaseTTLMS: 3_600_000,
					ClientID:   "rcb",
				}); err != nil {
					tb.Fatalf("ConfirmLease: %v", err)
				}
				leased++
			}
		}
	}
	if leased != rcbRuns {
		tb.Fatalf("leased %d Start jobs, want %d", leased, rcbRuns)
	}
	if steps {
		// a step job due later than a few seconds goes to L0, and a spill
		// moves only the hot window, so every step job is due within 200 ms.
		at := now + 10
		for i := range h.runs {
			resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: h.runs[i].stepPtr,
				ItemID:  []byte(fmt.Sprintf("rcb-step-%d", i)),
				GroupID: h.runs[i].id,
				AtMS:    at + int64(i/rcbScopes),
				Payload: []byte("step"),
			})
			if err != nil {
				tb.Fatalf("Enqueue step %d: %v", i, err)
			}
			h.runs[i].step = resp.ItemIDHash
		}
	}
	if spill {
		// one spill call can leave part of the hot window, so spill until the
		// cold item count stops growing.
		for prev := int64(-1); ; {
			for s := 0; s < rcbScopes; s++ {
				if err := tbl.spillPointerUpTo(h.runs[s].stepPtr, 0, tbl.Stats().PersistedCommitLSN); err != nil {
					tb.Fatalf("spillPointerUpTo: %v", err)
				}
			}
			if err := cold.FlushUpTo(ctx, 1, tbl.Stats().PersistedCommitLSN); err != nil {
				tb.Fatalf("FlushUpTo: %v", err)
			}
			got := int64(tbl.Stats().ColdItemCount)
			if got == prev {
				break
			}
			prev = got
		}
		if got := tbl.Stats().ColdItemCount; got < rcbRuns*9/10 {
			tb.Fatalf("cold items = %d, want most of %d step jobs", got, rcbRuns)
		}
	}
	return h
}

type rcbPhantom struct {
	run *rcbRun
	key queue.ItemKey
}

// addPhantoms counts one job that does not exist in each run i with
// i%rcbEvery == round%rcbEvery, up to n runs.  reconcile repairs each one with
// a DropMissing record.
func (h *rcbTable) addPhantoms(round, n int) []rcbPhantom {
	h.tbl.cmu.Lock()
	defer h.tbl.cmu.Unlock()
	r := h.tbl.runs
	r.mu.Lock()
	defer r.mu.Unlock()
	var added []rcbPhantom
	for i := round % rcbEvery; i < len(h.runs) && len(added) < n; i += rcbEvery {
		key := queue.HashItemID([]byte(fmt.Sprintf("rcb-phantom-%d", h.seq.Add(1))))
		if r.addItemLocked(r.runIdx[h.runs[i].id], key, h.runs[i].startPtr.PointerHash()) {
			added = append(added, rcbPhantom{
				run: &h.runs[i],
				key: key,
			})
		}
	}
	return added
}

// dropSteps removes the count of the step job of each run i with
// i%rcbEvery == round%rcbEvery, up to n runs, and leaves the job live.
// reconcile repairs each one with an AddMissing record.
func (h *rcbTable) dropSteps(round, n int) int {
	h.tbl.cmu.Lock()
	defer h.tbl.cmu.Unlock()
	r := h.tbl.runs
	r.mu.Lock()
	defer r.mu.Unlock()
	dropped := 0
	for i := round % rcbEvery; i < len(h.runs) && dropped < n; i += rcbEvery {
		iIdx, ok := r.itemToIdx[h.runs[i].step]
		if !ok {
			continue
		}
		r.unlinkItemFromBothLocked(iIdx, true)
		dropped++
	}
	return dropped
}

// sweep runs reconcile passes until want records of kind are staged.  it
// returns the duration of each pass.
func (h *rcbTable) sweep(kind uint8, want int, stop *atomic.Bool) ([]time.Duration, error) {
	ctx := context.Background()
	var passes []time.Duration
	got := 0
	for p := 0; got < want; p++ {
		if p >= rcbMaxPasses {
			return passes, fmt.Errorf("staged %d of %d %s records in %d passes", got, want, ReconcileKindName(kind), p)
		}
		if stop != nil && stop.Load() {
			return passes, nil
		}
		t0 := time.Now()
		stats, err := h.tbl.ReconcileRunTracker(ctx, ReconcileOptions{})
		passes = append(passes, time.Since(t0))
		if err != nil {
			return passes, err
		}
		got += stats.Staged[kind]
	}
	return passes, nil
}

// cmuProbe locks and unlocks cmu in a loop and records how long each lock
// waits.  the longest wait is close to the longest time that another
// goroutine kept cmu locked.
type cmuProbe struct {
	stop  atomic.Bool
	done  chan struct{}
	waits []time.Duration
}

func startCmuProbe(tbl *Table) *cmuProbe {
	p := &cmuProbe{
		done: make(chan struct{}),
	}
	go func() {
		defer close(p.done)
		for !p.stop.Load() {
			t0 := time.Now()
			tbl.cmu.Lock()
			w := time.Since(t0)
			tbl.cmu.Unlock()
			p.waits = append(p.waits, w)
			time.Sleep(20 * time.Microsecond)
		}
	}()
	return p
}

func (p *cmuProbe) finish() []time.Duration {
	p.stop.Store(true)
	<-p.done
	return p.waits
}

func rcbPct(d []time.Duration, q float64) float64 {
	if len(d) == 0 {
		return 0
	}
	slices.Sort(d)
	i := int(q * float64(len(d)-1))
	return float64(d[i].Nanoseconds()) / 1e3
}

// checkRepairs fails b when the table applied fewer than want repairs of kind.
func (h *rcbTable) checkRepairs(b *testing.B, kind uint8, want int) {
	if got := h.tbl.RunTrackerStats().Repairs[kind]; got < uint64(want) {
		b.Fatalf("%s repairs = %d, want %d", ReconcileKindName(kind), got, want)
	}
}

func rcbReport(b *testing.B, prefix string, d []time.Duration) {
	b.ReportMetric(rcbPct(d, 0.50), prefix+"_p50_us")
	b.ReportMetric(rcbPct(d, 0.99), prefix+"_p99_us")
	b.ReportMetric(rcbPct(d, 1.0), prefix+"_max_us")
}

func rcbVariants() []struct {
	name  string
	spill bool
} {
	return []struct {
		name  string
		spill bool
	}{
		{
			name:  "hot",
			spill: false,
		},
		{
			name:  "cold",
			spill: true,
		},
	}
}

// BenchmarkReconcileDropMissing measures a sweep that repairs 1k counted jobs
// that do not exist.  in the cold variant each run has a step job in cold
// storage, so the cold index is not empty.  one op is one sweep.
func BenchmarkReconcileDropMissing(b *testing.B) {
	for _, v := range rcbVariants() {
		b.Run(v.name, func(b *testing.B) {
			h := newRcbTable(b, v.spill, v.spill)
			var passes, waits []time.Duration
			var elapsed time.Duration
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				if n := len(h.addPhantoms(i, rcbFalse)); n != rcbFalse {
					b.Fatalf("added %d phantoms, want %d", n, rcbFalse)
				}
				runtime.GC()
				probe := startCmuProbe(h.tbl)
				b.StartTimer()
				t0 := time.Now()
				p, err := h.sweep(ReconcileKindDropMissing, rcbFalse, nil)
				elapsed += time.Since(t0)
				b.StopTimer()
				waits = append(waits, probe.finish()...)
				if err != nil {
					b.Fatalf("sweep: %v", err)
				}
				passes = append(passes, p...)
				b.StartTimer()
			}
			h.checkRepairs(b, ReconcileKindDropMissing, b.N*rcbFalse)
			b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N*rcbFalse), "ns/key")
			b.ReportMetric(float64(len(passes))/float64(b.N), "passes/op")
			rcbReport(b, "pass", passes)
			rcbReport(b, "cmu_wait", waits)
		})
	}
}

// BenchmarkReconcileDropMissingApply stages 1k DropMissing records by hand,
// one key each, and measures only the commit and apply of each record.
func BenchmarkReconcileDropMissingApply(b *testing.B) {
	for _, v := range rcbVariants() {
		b.Run(v.name, func(b *testing.B) {
			h := newRcbTable(b, v.spill, v.spill)
			ctx := context.Background()
			var applies []time.Duration
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				recs := h.addPhantoms(i, rcbFalse)
				if len(recs) != rcbFalse {
					b.Fatalf("added %d phantoms, want %d", len(recs), rcbFalse)
				}
				runtime.GC()
				b.StartTimer()
				for _, r := range recs {
					or, err := h.tbl.prepareOverlayRec([]Mutation{{
						Op:            OpReconcileRun,
						ReconcileKind: ReconcileKindDropMissing,
						GroupID:       r.run.id,
						Pointer:       queue.FinalizePointer(r.run.startPtr.Scope),
						NowMS:         h.tbl.stampedNowMS(),
						Payload:       encodeReconcileKeys([]queue.ItemKey{r.key}),
					}}, true)
					if err != nil {
						b.Fatalf("prepareOverlayRec: %v", err)
					}
					s, err := h.tbl.stagePreparedBypassLocked(or)
					if err != nil {
						b.Fatalf("stage: %v", err)
					}
					t0 := time.Now()
					if err := h.tbl.finishReconcileRecord(ctx, s, or); err != nil {
						b.Fatalf("finishReconcileRecord: %v", err)
					}
					applies = append(applies, time.Since(t0))
				}
			}
			h.checkRepairs(b, ReconcileKindDropMissing, b.N*rcbFalse)
			rcbReport(b, "apply", applies)
		})
	}
}

// BenchmarkReconcileAddMissing measures a sweep that repairs 1k live step jobs
// that the tracker does not count.  in the cold variant the step jobs are in
// cold storage.  a probe goroutine records how long it waits for cmu.
func BenchmarkReconcileAddMissing(b *testing.B) {
	for _, v := range rcbVariants() {
		b.Run(v.name, func(b *testing.B) {
			h := newRcbTable(b, true, v.spill)
			var passes, waits []time.Duration
			var elapsed time.Duration
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				if n := h.dropSteps(i, rcbFalse); n != rcbFalse {
					b.Fatalf("dropped %d counts, want %d", n, rcbFalse)
				}
				runtime.GC()
				probe := startCmuProbe(h.tbl)
				b.StartTimer()
				t0 := time.Now()
				p, err := h.sweep(ReconcileKindAddMissing, rcbFalse, nil)
				elapsed += time.Since(t0)
				b.StopTimer()
				waits = append(waits, probe.finish()...)
				if err != nil {
					b.Fatalf("sweep: %v", err)
				}
				passes = append(passes, p...)
				b.StartTimer()
			}
			h.checkRepairs(b, ReconcileKindAddMissing, b.N*rcbFalse)
			b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N*rcbFalse), "ns/key")
			b.ReportMetric(float64(len(passes))/float64(b.N), "passes/op")
			rcbReport(b, "pass", passes)
			rcbReport(b, "cmu_wait", waits)
		})
	}
}

const (
	rcbFgWorkers  = 4
	rcbFgDuration = 2 * time.Second
	rcbFgPause    = 100 * time.Microsecond
)

// BenchmarkReconcileForeground runs rcbFgWorkers goroutines that enqueue,
// claim and ack while reconcile passes run back to back.  before each sweep
// it makes 500 DropMissing and 500 AddMissing false counts.  it reports the
// latency of the foreground ops.  run it with -benchtime=1x.
func BenchmarkReconcileForeground(b *testing.B) {
	for _, v := range rcbVariants() {
		b.Run(v.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				h := newRcbTable(b, true, v.spill)
				runtime.GC()
				b.StartTimer()
				rcbForeground(b, h)
			}
		})
	}
}

func rcbForeground(b *testing.B, h *rcbTable) {
	ctx := context.Background()
	var stop atomic.Bool
	var wg sync.WaitGroup
	enq := make([][]time.Duration, rcbFgWorkers)
	clm := make([][]time.Duration, rcbFgWorkers)
	ack := make([][]time.Duration, rcbFgWorkers)
	now := h.clk.NowMS()
	for w := 0; w < rcbFgWorkers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			ptr := makeRunTestPtr(makeFullScope(600, 1, 1, uint64(9000+w)), 1)
			gid := makeGroupIDWithTS(now, uint64(9_000_000+w))
			payload := make([]byte, 64)
			for n := 0; !stop.Load(); n++ {
				t0 := time.Now()
				if _, err := h.tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(fmt.Sprintf("rcb-fg-%d-%d", w, n)),
					GroupID: gid,
					AtMS:    now,
					Payload: payload,
				}); err != nil {
					b.Errorf("Enqueue: %v", err)
					return
				}
				t1 := time.Now()
				cl, err := h.tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
					Pointer:    ptr,
					MaxItems:   1,
					LeaseTTLMS: 3_600_000,
					ClientID:   "rcb-fg",
				})
				if err != nil || len(cl.Items) != 1 {
					b.Errorf("ClaimBatch: items=%d err=%v", len(cl.Items), err)
					return
				}
				t2 := time.Now()
				if err := h.tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: cl.Items[0].ItemIDHash,
					LeaseToken: cl.Items[0].LeaseToken,
					ClientID:   "rcb-fg",
				}); err != nil {
					b.Errorf("AckLease: %v", err)
					return
				}
				t3 := time.Now()
				enq[w] = append(enq[w], t1.Sub(t0))
				clm[w] = append(clm[w], t2.Sub(t1))
				ack[w] = append(ack[w], t3.Sub(t2))
				time.Sleep(rcbFgPause)
			}
		}(w)
	}

	var passes []time.Duration
	repairs := 0
	var staged [reconcileKindCount]int
	deadline := time.Now().Add(rcbFgDuration)
	for round := 0; time.Now().Before(deadline); round++ {
		drops := len(h.addPhantoms(round, rcbFalse/2))
		adds := h.dropSteps(round+rcbEvery/2, rcbFalse/2)
		want := drops + adds
		got := 0
		for p := 0; got < want && time.Now().Before(deadline); p++ {
			if p >= rcbMaxPasses {
				b.Fatalf("round %d repaired %d of %d", round, got, want)
			}
			t0 := time.Now()
			stats, err := h.tbl.ReconcileRunTracker(ctx, ReconcileOptions{})
			passes = append(passes, time.Since(t0))
			if err != nil {
				b.Fatalf("ReconcileRunTracker: %v", err)
			}
			got += stats.Staged[ReconcileKindDropMissing] + stats.Staged[ReconcileKindAddMissing]
			staged[ReconcileKindDropMissing] += stats.Staged[ReconcileKindDropMissing]
			staged[ReconcileKindAddMissing] += stats.Staged[ReconcileKindAddMissing]
		}
		repairs += got
	}
	stop.Store(true)
	wg.Wait()

	all := func(per [][]time.Duration) []time.Duration {
		var out []time.Duration
		for _, d := range per {
			out = append(out, d...)
		}
		return out
	}
	e, c, a := all(enq), all(clm), all(ack)
	rcbReport(b, "enq", e)
	rcbReport(b, "claim", c)
	rcbReport(b, "ack", a)
	rcbReport(b, "pass", passes)
	b.ReportMetric(float64(len(e))/rcbFgDuration.Seconds(), "fg_cycles/s")
	b.ReportMetric(float64(repairs)/rcbFgDuration.Seconds(), "repairs/s")
	b.ReportMetric(float64(staged[ReconcileKindDropMissing])/rcbFgDuration.Seconds(), "drop_repairs/s")
	b.ReportMetric(float64(staged[ReconcileKindAddMissing])/rcbFgDuration.Seconds(), "add_repairs/s")
	b.ReportMetric(float64(len(passes))/rcbFgDuration.Seconds(), "passes/s")
}

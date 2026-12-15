package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

// these benchmarks measure the stage 5.1a workloads of
// docs/plans/011-statestore-shard-runtime.md.  each round sends k requests
// at the same time to one run, so all k requests fall in one 2 ms WAL group
// commit.  they use only the public engine API, so the same file also runs
// on the tree before stage 5.

const s5bPayloadBytes = 256

type s5bMode struct {
	name string
	hook bool
}

// s5bModes lists the two ways a primary acknowledges a write.  Buffered2ms
// returns before the WAL sync, and the WAL syncs every 2 ms.  HookSync waits
// inside a LocalSyncReplicationHook for the WAL sync that contains its record,
// which is the shape of a replicated write.
var s5bModes = []s5bMode{
	{
		name: "Buffered2ms",
		hook: false,
	},
	{
		name: "HookSync",
		hook: true,
	},
}

type s5bEnv struct {
	eng   *Engine
	clock *atomicBenchClock
	acct  uuid.UUID
	fn    uuid.UUID
	evt   [][]byte
	rng   *sim.Rand
	data  []byte
	// created lists the runs made since the last batch of rounds.
	// s5bRounds deletes them between batches so the slab arena stays
	// bounded for any b.N.
	created []ulid.ULID
}

// s5bCountingFS counts the Pread calls on cold block files.
type s5bCountingFS struct {
	sys.FileStore
	preads atomic.Int64
}

func (c *s5bCountingFS) Lock(name string) (io.Closer, error) {
	if l, ok := c.FileStore.(sys.Locker); ok {
		return l.Lock(name)
	}
	return nopCloser{}, nil
}

func (c *s5bCountingFS) Open(name string) (sys.File, error) {
	f, err := c.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &s5bCountingFile{
		File: f,
		c:    c,
	}, nil
}

type s5bCountingFile struct {
	sys.File
	c *s5bCountingFS
}

func (f *s5bCountingFile) Pread(p []byte, off int64) (int, error) {
	f.c.preads.Add(1)
	return f.File.Pread(p, off)
}

func newS5BEnv(tb testing.TB, mode s5bMode, sprigs int, coldFS sys.FileStore) *s5bEnv {
	tb.Helper()
	root := tb.TempDir()
	walFS, err := sys.NewOSFileStore(filepath.Join(root, "wal"))
	if err != nil {
		tb.Fatalf("NewOSFileStore(wal): %v", err)
	}
	if coldFS == nil {
		osCold, err := sys.NewOSFileStore(filepath.Join(root, "cold"))
		if err != nil {
			tb.Fatalf("NewOSFileStore(cold): %v", err)
		}
		coldFS = osCold
	}
	clock := newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
	opts := []Option{
		WithClock(clock),
		WithShardID(1),
		WithArenaBytes(256 << 20),
		WithMaxRuns(1 << 18),
		WithNumSprigs(sprigs),
		WithTombstoneTTL(time.Second),
		WithFlushAge(time.Hour),
		WithColdStore(coldFS, cold.WithSyncIO(true)),
		WithKeyTTL(24 * time.Hour),
	}
	var hook *syncWALCommitHook
	if mode.hook {
		// T_wal = 0 makes every write wait for a WAL sync.  writers that
		// arrive during one sync share the next one.
		hook = &syncWALCommitHook{}
		opts = append(opts,
			WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(64<<20)),
			WithWALDelay(0),
			WithCommitTracking(true),
			WithReplicationHook(hook),
		)
	} else {
		opts = append(opts,
			WithWALStore(walFS, wal.WithPerShardLSN(true), wal.WithSegmentBytes(64<<20)),
			WithWALDelay(2*time.Millisecond),
		)
	}
	eng, err := New(opts...)
	if err != nil {
		tb.Fatalf("New: %v", err)
	}
	if hook != nil {
		hook.eng.Store(eng)
	}
	tb.Cleanup(func() { _ = eng.Close() })
	rng := sim.NewRand(51_000)
	data := bytes.Repeat([]byte("s"), s5bPayloadBytes)
	data[0], data[len(data)-1] = '"', '"'
	return &s5bEnv{
		eng:   eng,
		clock: clock,
		acct:  rng.NewUUID(),
		fn:    rng.NewUUID(),
		evt:   [][]byte{[]byte(`{"name":"bench/stage5"}`)},
		rng:   rng,
		data:  data,
	}
}

func (env *s5bEnv) newRunID() ulid.ULID {
	id := env.rng.NewULID(uint64(env.clock.NowMS()))
	env.created = append(env.created, id)
	return id
}

// deleteCreated deletes every run made since the last call.  a run that a
// round already deleted returns ErrNotFound.
func (env *s5bEnv) deleteCreated(tb testing.TB) {
	tb.Helper()
	ctx := context.Background()
	for _, id := range env.created {
		err := env.eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: id})
		if err != nil && !errors.Is(err, record.ErrNotFound) {
			tb.Fatalf("DeleteRecord: %v", err)
		}
	}
	env.created = env.created[:0]
}

func (env *s5bEnv) createRun(tb testing.TB) ulid.ULID {
	tb.Helper()
	id := env.newRunID()
	if _, err := env.eng.CreateRecord(context.Background(), makeBenchCreateReq(id, env.acct, env.fn, "", env.evt)); err != nil {
		tb.Fatalf("CreateRecord: %v", err)
	}
	return id
}

func (env *s5bEnv) walMark(tb testing.TB) (records, rawBytes int64) {
	tb.Helper()
	if err := env.eng.FlushWAL(); err != nil {
		tb.Fatalf("FlushWAL: %v", err)
	}
	st := env.eng.WALStats()
	return st.RecordsWritten, st.RawBytesWritten
}

// s5bOutcome is what one request in a round returned.  applied is true when
// the request changed the run and so must have a WAL record.
type s5bOutcome struct {
	applied bool
	err     error
}

// s5bResult collects the latency of every request and the counters that the
// stage 5.2 decision reads.
type s5bResult struct {
	samples   []int64
	requests  int64
	applied   int64
	rejected  int64
	mallocs   uint64
	allocB    uint64
	numGC     uint32
	pauseNS   uint64
	walRecs   int64
	walBytes  int64
	elapsedNS int64
}

func (r *s5bResult) report(b *testing.B) {
	b.Helper()
	p50, p99, p999, maxUS := computePercentilesUS(r.samples)
	reportPercentileUS(b, p50, "p50_us")
	reportPercentileUS(b, p99, "p99_us")
	reportPercentileUS(b, p999, "p999_us")
	reportPercentileUS(b, maxUS, "max_us")
	if r.requests == 0 {
		return
	}
	n := float64(r.requests)
	b.ReportMetric(float64(r.mallocs)/n, "allocs/req")
	b.ReportMetric(float64(r.allocB)/n, "B/req")
	b.ReportMetric(float64(r.pauseNS)/n, "gc_pause_ns/req")
	b.ReportMetric(float64(r.numGC), "gcs")
	b.ReportMetric(float64(r.rejected)/n, "rejected/req")
	// a WAL record that is not the record of an applied request cannot
	// succeed.  it is written and replicated for nothing.
	wasted := r.walRecs - r.applied
	b.ReportMetric(float64(wasted), "wasted_wal_recs")
	if r.walRecs > 0 {
		b.ReportMetric(float64(r.walBytes)/float64(r.walRecs), "wal_B/rec")
		b.ReportMetric(float64(wasted)*float64(r.walBytes)/float64(r.walRecs), "wasted_wal_B")
	}
	if r.elapsedNS > 0 {
		b.ReportMetric(n/(float64(r.elapsedNS)/1e9), "req/s")
	}
}

// s5bBatchRounds is the most rounds that s5bRounds prepares at one time.
// without a limit, a large b.N fills the slab arena and the benchmark fails
// with ErrOutOfMemory.
const s5bBatchRounds = 512

// s5bRounds runs b.N rounds in batches of at most s5bBatchRounds.  in each
// round k workers send one request each at the same time.  prepare runs
// before each batch with the timer stopped and makes the state of every
// round in the batch.  op returns the outcome of request w in round r of the
// batch.  verify checks the outcomes of one round against the outcome of the
// same requests run one at a time.  the runs of a batch are deleted after it,
// and that work is not in the latency, allocation or WAL counts.
func s5bRounds(
	b *testing.B,
	env *s5bEnv,
	k int,
	prepare func(rounds int),
	op func(r, w int) s5bOutcome,
	verify func(r int, out []s5bOutcome) error,
) {
	b.Helper()
	start := make([]chan int, k)
	for i := range start {
		start[i] = make(chan int, 1)
	}
	out := make([]s5bOutcome, k)
	lat := make([][]int64, k)
	for i := range lat {
		lat[i] = make([]int64, 0, b.N)
	}
	var wg sync.WaitGroup
	var workers sync.WaitGroup
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			for w := range start {
				close(start[w])
			}
			workers.Wait()
		})
	}
	defer stop()
	for w := 0; w < k; w++ {
		workers.Add(1)
		go func(w int) {
			defer workers.Done()
			for r := range start[w] {
				t0 := time.Now()
				o := op(r, w)
				lat[w] = append(lat[w], time.Since(t0).Nanoseconds())
				out[w] = o
				wg.Done()
			}
		}(w)
	}

	var res s5bResult
	var ms0, ms1 runtime.MemStats
	b.ReportAllocs()
	b.ResetTimer()
	b.StopTimer()
	for done := 0; done < b.N; {
		n := min(s5bBatchRounds, b.N-done)
		env.deleteCreated(b)
		prepare(n)
		walRecs0, walBytes0 := env.walMark(b)
		runtime.GC()
		runtime.ReadMemStats(&ms0)
		b.StartTimer()
		t0 := time.Now()
		for r := 0; r < n; r++ {
			wg.Add(k)
			for w := 0; w < k; w++ {
				start[w] <- r
			}
			wg.Wait()
			for w := 0; w < k; w++ {
				if out[w].applied {
					res.applied++
				} else {
					res.rejected++
				}
			}
			if err := verify(r, out); err != nil {
				b.Fatalf("round %d: %v", done+r, err)
			}
		}
		res.elapsedNS += time.Since(t0).Nanoseconds()
		b.StopTimer()
		runtime.ReadMemStats(&ms1)
		walRecs1, walBytes1 := env.walMark(b)
		res.mallocs += ms1.Mallocs - ms0.Mallocs
		res.allocB += ms1.TotalAlloc - ms0.TotalAlloc
		res.numGC += ms1.NumGC - ms0.NumGC
		res.pauseNS += ms1.PauseTotalNs - ms0.PauseTotalNs
		res.walRecs += walRecs1 - walRecs0
		res.walBytes += walBytes1 - walBytes0
		done += n
	}
	stop()

	res.requests = int64(b.N) * int64(k)
	for w := range lat {
		res.samples = append(res.samples, lat[w]...)
	}
	res.report(b)
}

func s5bAllApplied(_ int, out []s5bOutcome) error {
	for w, o := range out {
		if o.err != nil {
			return fmt.Errorf("worker %d: %w", w, o.err)
		}
		if !o.applied {
			return fmt.Errorf("worker %d: request not applied", w)
		}
	}
	return nil
}

// BenchmarkStage5AppendItemContention sends k AppendItem requests with
// different step IDs to one run in each round.  DiffRuns sends the same k
// requests to k different runs.  stage 5.2 needs the SameRun p99 within 5%
// of the DiffRuns p99.
func BenchmarkStage5AppendItemContention(b *testing.B) {
	for _, mode := range s5bModes {
		b.Run(mode.name, func(b *testing.B) {
			for _, layout := range []string{"SameRun", "DiffRuns"} {
				b.Run(layout, func(b *testing.B) {
					for _, k := range []int{2, 4, 16, 64} {
						b.Run(fmt.Sprintf("k=%d", k), func(b *testing.B) {
							env := newS5BEnv(b, mode, 128, nil)
							ctx := context.Background()
							// a run gets at most 1,024 steps.  then the next round
							// moves to a new run, so the slab arena stays bounded.
							roundsPerRun := max(1, 1024/k)
							var runs [][]ulid.ULID
							prepare := func(rounds int) {
								groups := (rounds + roundsPerRun - 1) / roundsPerRun
								runs = make([][]ulid.ULID, groups)
								for g := range runs {
									if layout == "SameRun" {
										runs[g] = []ulid.ULID{env.createRun(b)}
										continue
									}
									runs[g] = make([]ulid.ULID, k)
									for w := range runs[g] {
										runs[g][w] = env.createRun(b)
									}
								}
							}
							stepIDs := make([][]string, roundsPerRun)
							for i := range stepIDs {
								stepIDs[i] = make([]string, k)
								for w := range stepIDs[i] {
									stepIDs[i][w] = fmt.Sprintf("r%04d-w%02d", i, w)
								}
							}
							op := func(r, w int) s5bOutcome {
								g := runs[r/roundsPerRun]
								id := g[0]
								if layout == "DiffRuns" {
									id = g[w]
								}
								_, err := env.eng.AppendItem(ctx, record.AppendItemReq{
									ID:     id,
									ItemID: stepIDs[r%roundsPerRun][w],
									Data:   env.data,
								})
								return s5bOutcome{
									applied: err == nil,
									err:     err,
								}
							}
							s5bRounds(b, env, k, prepare, op, s5bAllApplied)
						})
					}
				})
			}
		})
	}
}

// BenchmarkStage5Conflicts sends two requests that conflict to one run in
// each round.  the result reports how many WAL records were written for
// requests that did not change the run.
func BenchmarkStage5Conflicts(b *testing.B) {
	for _, mode := range s5bModes {
		b.Run(mode.name, func(b *testing.B) {
			b.Run("SameStepIDSameBytes", func(b *testing.B) { benchS5BSameStep(b, mode, true) })
			b.Run("SameStepIDDiffBytes", func(b *testing.B) { benchS5BSameStep(b, mode, false) })
			b.Run("AppendVsDelete", func(b *testing.B) { benchS5BAppendVsDelete(b, mode) })
			b.Run("DoubleCreate", func(b *testing.B) { benchS5BDoubleCreate(b, mode) })
			b.Run("MailboxSaveVsWait", func(b *testing.B) { benchS5BMailbox(b, mode) })
		})
	}
}

// benchS5BSameStep sends one step ID twice.  run one at a time, the first
// request saves the step.  the second returns ErrIdempotentItem with the same
// bytes and ErrDuplicateItem with different bytes.
func benchS5BSameStep(b *testing.B, mode s5bMode, sameBytes bool) {
	env := newS5BEnv(b, mode, 128, nil)
	ctx := context.Background()
	other := bytes.Clone(env.data)
	other[1] = 'o'
	var runs []ulid.ULID
	prepare := func(rounds int) {
		runs = make([]ulid.ULID, rounds)
		for i := range runs {
			runs[i] = env.createRun(b)
		}
	}
	op := func(r, w int) s5bOutcome {
		data := env.data
		if !sameBytes && w == 1 {
			data = other
		}
		_, err := env.eng.AppendItem(ctx, record.AppendItemReq{
			ID:     runs[r],
			ItemID: "dup",
			Data:   data,
		})
		if errors.Is(err, record.ErrDuplicateItem) || errors.Is(err, record.ErrIdempotentItem) {
			return s5bOutcome{}
		}
		return s5bOutcome{
			applied: err == nil,
			err:     err,
		}
	}
	verify := func(_ int, out []s5bOutcome) error {
		applied := 0
		for w, o := range out {
			if o.err != nil {
				return fmt.Errorf("worker %d: %w", w, o.err)
			}
			if o.applied {
				applied++
			}
		}
		if applied != 1 {
			return fmt.Errorf("%d requests saved the step, want 1", applied)
		}
		return nil
	}
	s5bRounds(b, env, 2, prepare, op, verify)
}

// benchS5BAppendVsDelete sends AppendItem and DeleteRecord to one run.  run
// one at a time, the delete always succeeds and the append succeeds only
// when it comes first.
func benchS5BAppendVsDelete(b *testing.B, mode s5bMode) {
	env := newS5BEnv(b, mode, 128, nil)
	ctx := context.Background()
	var runs []ulid.ULID
	prepare := func(rounds int) {
		runs = make([]ulid.ULID, rounds)
		for i := range runs {
			runs[i] = env.createRun(b)
		}
	}
	op := func(r, w int) s5bOutcome {
		if w == 0 {
			err := env.eng.DeleteRecord(ctx, record.DeleteRecordReq{ID: runs[r]})
			return s5bOutcome{
				applied: err == nil,
				err:     err,
			}
		}
		_, err := env.eng.AppendItem(ctx, record.AppendItemReq{
			ID:     runs[r],
			ItemID: "s1",
			Data:   env.data,
		})
		if errors.Is(err, record.ErrNotFound) {
			return s5bOutcome{}
		}
		return s5bOutcome{
			applied: err == nil,
			err:     err,
		}
	}
	verify := func(_ int, out []s5bOutcome) error {
		for w, o := range out {
			if o.err != nil {
				return fmt.Errorf("worker %d: %w", w, o.err)
			}
		}
		if !out[0].applied {
			return errors.New("delete not applied")
		}
		return nil
	}
	s5bRounds(b, env, 2, prepare, op, verify)
}

// benchS5BDoubleCreate sends two CreateRecord requests with one run ID.  run
// one at a time, the first creates the run and the second returns
// ErrAlreadyExists.
func benchS5BDoubleCreate(b *testing.B, mode s5bMode) {
	env := newS5BEnv(b, mode, 128, nil)
	ctx := context.Background()
	var reqs []record.CreateRecordReq
	prepare := func(rounds int) {
		reqs = make([]record.CreateRecordReq, rounds)
		for i := range reqs {
			reqs[i] = makeBenchCreateReq(env.newRunID(), env.acct, env.fn, "", env.evt)
		}
	}
	op := func(r, _ int) s5bOutcome {
		_, err := env.eng.CreateRecord(ctx, reqs[r])
		if errors.Is(err, record.ErrAlreadyExists) {
			return s5bOutcome{}
		}
		return s5bOutcome{
			applied: err == nil,
			err:     err,
		}
	}
	verify := func(_ int, out []s5bOutcome) error {
		applied := 0
		for w, o := range out {
			if o.err != nil {
				return fmt.Errorf("worker %d: %w", w, o.err)
			}
			if o.applied {
				applied++
			}
		}
		if applied != 1 {
			return fmt.Errorf("%d creates applied, want 1", applied)
		}
		return nil
	}
	s5bRounds(b, env, 2, prepare, op, verify)
}

// benchS5BMailbox sends a mailbox save and a mailbox wait to one run.  run
// one at a time, both change the run.  the wait either registers or takes
// the saved item, and the save either wakes the wait or only saves.
func benchS5BMailbox(b *testing.B, mode s5bMode) {
	env := newS5BEnv(b, mode, 128, nil)
	ctx := context.Background()
	var runs []ulid.ULID
	prepare := func(rounds int) {
		runs = make([]ulid.ULID, rounds)
		for i := range runs {
			runs[i] = env.createRun(b)
		}
	}
	var wakes atomic.Int64
	op := func(r, w int) s5bOutcome {
		var (
			wake *record.MailboxWake
			err  error
		)
		if w == 0 {
			wake, err = env.eng.SaveMailboxItem(ctx, runs[r], record.MailboxAppendReq{
				Mailbox: "mb",
				ItemID:  "m1",
				Value:   env.data,
				ItemTag: "mb",
			})
		} else {
			wake, err = env.eng.RecordMailboxWait(ctx, runs[r], record.MailboxWait{
				Mailbox: "mb",
				WaitID:  "w1",
			})
		}
		if wake != nil {
			wakes.Add(1)
		}
		return s5bOutcome{
			applied: err == nil,
			err:     err,
		}
	}
	verify := func(_ int, out []s5bOutcome) error {
		return s5bAllApplied(0, out)
	}
	s5bRounds(b, env, 2, prepare, op, verify)
	b.ReportMetric(float64(wakes.Load())/float64(b.N), "wakes/round")
}

// BenchmarkStage5MixedHotCold runs hot AppendItem writes across 128 sprigs
// while one request in eight reads a TierCold run from disk via LoadSections
// (without promoting it to DRAM, so cold reads continue for any b.N without
// depleting the cold set).  The hot p99 must not grow behind the cold reads.
func BenchmarkStage5MixedHotCold(b *testing.B) {
	for _, mode := range s5bModes {
		b.Run(mode.name, func(b *testing.B) {
			root := b.TempDir()
			rawCold, err := sys.NewOSFileStore(filepath.Join(root, "cold"))
			if err != nil {
				b.Fatalf("NewOSFileStore(cold): %v", err)
			}
			counting := &s5bCountingFS{FileStore: rawCold}
			env := newS5BEnv(b, mode, 128, counting)
			ctx := context.Background()

			const (
				numCold = 1024
				numHot  = 128
			)
			coldIDs := make([]ulid.ULID, numCold)
			for i := range coldIDs {
				coldIDs[i] = env.createRun(b)
				if _, err := env.eng.AppendItem(ctx, record.AppendItemReq{
					ID:     coldIDs[i],
					ItemID: "base",
					Data:   env.data,
				}); err != nil {
					b.Fatalf("AppendItem base: %v", err)
				}
			}
			if err := env.eng.FlushWAL(); err != nil {
				b.Fatalf("FlushWAL: %v", err)
			}
			for _, id := range coldIDs {
				if err := env.eng.FlushRun(id); err != nil {
					b.Fatalf("FlushRun: %v", err)
				}
			}
			type hotSlot struct {
				mu    sync.Mutex
				id    ulid.ULID
				steps int
			}
			hot := make([]hotSlot, numHot)
			for i := range hot {
				hot[i].id = env.createRun(b)
			}

			var (
				seq     atomic.Uint64
				mu      sync.Mutex
				hotLat  []int64
				coldLat []int64
			)
			// env.rng and env.created are not safe for concurrent use.  the
			// RunParallel workers make each new run ID under mu.
			newHotRun := func() (ulid.ULID, error) {
				mu.Lock()
				id := env.newRunID()
				mu.Unlock()
				_, err := env.eng.CreateRecord(ctx, makeBenchCreateReq(id, env.acct, env.fn, "", env.evt))
				return id, err
			}
			preads0 := counting.preads.Load()
			var ms0, ms1 runtime.MemStats
			runtime.ReadMemStats(&ms0)
			b.ReportAllocs()
			b.ResetTimer()
			t0 := time.Now()
			b.SetParallelism(8)
			b.RunParallel(func(pb *testing.PB) {
				localHot := make([]int64, 0, 1024)
				localCold := make([]int64, 0, 128)
				for pb.Next() {
					n := seq.Add(1)
					if n%8 == 0 {
						c := int((n / 8) % numCold)
						t := time.Now()
						_, err := env.eng.LoadSections(ctx, coldIDs[c], record.SectionMeta|record.SectionEvents|record.SectionItems)
						localCold = append(localCold, time.Since(t).Nanoseconds())
						if err != nil {
							b.Errorf("cold LoadSections: %v", err)
							return
						}
						continue
					}
					hs := &hot[n%numHot]
					hs.mu.Lock()
					if hs.steps == 512 {
						if err := engDelete(ctx, env.eng, hs.id); err != nil {
							hs.mu.Unlock()
							b.Errorf("hot rotate Delete: %v", err)
							return
						}
						id, err := newHotRun()
						if err != nil {
							hs.mu.Unlock()
							b.Errorf("hot rotate CreateRecord: %v", err)
							return
						}
						hs.id = id
						hs.steps = 0
					}
					hs.steps++
					step := fmt.Sprintf("h%06d", hs.steps)
					t := time.Now()
					_, err := env.eng.AppendItem(ctx, record.AppendItemReq{
						ID:     hs.id,
						ItemID: step,
						Data:   env.data,
					})
					localHot = append(localHot, time.Since(t).Nanoseconds())
					hs.mu.Unlock()
					if err != nil {
						b.Errorf("hot AppendItem: %v", err)
						return
					}
				}
				mu.Lock()
				hotLat = append(hotLat, localHot...)
				coldLat = append(coldLat, localCold...)
				mu.Unlock()
			})
			elapsed := time.Since(t0)
			b.StopTimer()
			runtime.ReadMemStats(&ms1)

			hp50, hp99, _, _ := computePercentilesUS(hotLat)
			cp50, cp99, _, _ := computePercentilesUS(coldLat)
			reportPercentileUS(b, hp50, "hot_p50_us")
			reportPercentileUS(b, hp99, "hot_p99_us")
			reportPercentileUS(b, cp50, "cold_p50_us")
			reportPercentileUS(b, cp99, "cold_p99_us")
			total := float64(len(hotLat) + len(coldLat))
			if total > 0 {
				b.ReportMetric(float64(counting.preads.Load()-preads0)/float64(max(1, len(coldLat))), "preads/cold_req")
				b.ReportMetric(float64(ms1.PauseTotalNs-ms0.PauseTotalNs)/total, "gc_pause_ns/req")
				b.ReportMetric(total/elapsed.Seconds(), "req/s")
			}
		})
	}
}

// BenchmarkStage5FollowerApply measures how many run WAL records per second
// one follower shard appends, syncs and applies.  a primary with a
// MutationObserver produces the records before the timer starts.  each batch
// is 256 records and carries a leader commit that covers the whole batch.
func BenchmarkStage5FollowerApply(b *testing.B) {
	for _, walKind := range []string{"OSWAL", "SimWAL"} {
		b.Run(walKind, func(b *testing.B) {
			ctx := context.Background()
			clk := newAtomicBenchClock(time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
			var (
				capMu    sync.Mutex
				captured []wal.Record
			)
			var primary *Engine
			primary, err := New(
				WithShardID(61),
				WithClock(clk),
				WithWALStore(sim.NewSimFS(sim.NewRand(61))),
				WithWALDelay(0),
				WithKeyTTL(time.Hour),
				WithArenaBytes(512<<20),
				WithMaxRuns(1<<18),
				WithMutationObserver(func(rec wal.Record, waitLocal func() error) error {
					if err := waitLocal(); err != nil {
						return err
					}
					rec.Payload = bytes.Clone(rec.Payload)
					capMu.Lock()
					captured = append(captured, rec)
					capMu.Unlock()
					// the primary is the only replica, so a record commits when
					// the local WAL has it.
					primary.SetCommittedLSN(rec.LSN)
					return nil
				}),
			)
			if err != nil {
				b.Fatalf("New primary: %v", err)
			}
			b.Cleanup(func() { _ = primary.Close() })

			var followerWAL sys.FileStore
			if walKind == "OSWAL" {
				osFS, err := sys.NewOSFileStore(filepath.Join(b.TempDir(), "wal"))
				if err != nil {
					b.Fatalf("NewOSFileStore: %v", err)
				}
				followerWAL = osFS
			} else {
				followerWAL = sim.NewSimFS(sim.NewRand(62))
			}
			follower, err := New(
				WithShardID(61),
				WithClock(clk),
				WithWALStore(followerWAL, wal.WithPerShardLSN(true), wal.WithSegmentBytes(64<<20)),
				WithWALDelay(0),
				WithCommitTracking(true),
				WithKeyTTL(time.Hour),
				WithArenaBytes(512<<20),
				WithMaxRuns(1<<18),
			)
			if err != nil {
				b.Fatalf("New follower: %v", err)
			}
			b.Cleanup(func() { _ = follower.Close() })
			if _, _, _, err := follower.Fence(); err != nil {
				b.Fatalf("Fence: %v", err)
			}
			follower.UnfenceFollower(1)

			// each run gets one create, eight steps and one delete.  this is
			// the mix of the stage 0 load harness with more steps per run.
			rng := sim.NewRand(63)
			acct, fn := rng.NewUUID(), rng.NewUUID()
			evt := [][]byte{[]byte(`{"name":"bench/stage5/apply"}`)}
			data := bytes.Repeat([]byte("f"), s5bPayloadBytes)
			data[0], data[len(data)-1] = '"', '"'
			for {
				capMu.Lock()
				n := len(captured)
				capMu.Unlock()
				if n >= b.N {
					break
				}
				id := rng.NewULID(uint64(clk.NowMS()))
				if _, err := primary.CreateRecord(ctx, makeBenchCreateReq(id, acct, fn, "", evt)); err != nil {
					b.Fatalf("CreateRecord: %v", err)
				}
				for s := 0; s < 8; s++ {
					if _, err := primary.AppendItem(ctx, record.AppendItemReq{
						ID:     id,
						ItemID: fmt.Sprintf("s%d", s),
						Data:   data,
					}); err != nil {
						b.Fatalf("AppendItem: %v", err)
					}
				}
				if err := engDelete(ctx, primary, id); err != nil {
					b.Fatalf("DeleteRecord: %v", err)
				}
				clk.ms.Add(1)
			}
			capMu.Lock()
			recs := captured[:b.N]
			capMu.Unlock()

			const batch = 256
			var ms0, ms1 runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&ms0)
			b.ReportAllocs()
			b.ResetTimer()
			t0 := time.Now()
			for i := 0; i < len(recs); i += batch {
				j := min(i+batch, len(recs))
				if err := follower.ApplyReplicatedWithCommit(recs[i:j], recs[j-1].LSN); err != nil {
					b.Fatalf("ApplyReplicatedWithCommit: %v", err)
				}
			}
			last := recs[len(recs)-1].LSN
			for follower.AppliedLSN() < last {
				if err := follower.FlushPendingReplicated(); err != nil {
					b.Fatalf("FlushPendingReplicated: %v", err)
				}
			}
			elapsed := time.Since(t0)
			b.StopTimer()
			runtime.ReadMemStats(&ms1)
			b.ReportMetric(float64(len(recs))/elapsed.Seconds(), "recs/s")
			b.ReportMetric(float64(ms1.PauseTotalNs-ms0.PauseTotalNs)/float64(len(recs)), "gc_pause_ns/rec")
		})
	}
}

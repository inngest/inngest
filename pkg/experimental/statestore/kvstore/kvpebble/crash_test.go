package kvpebble

import (
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/stretchr/testify/require"
)

// crashPoint is the file system as a crash at one moment leaves it.
type crashPoint struct {
	fs *vfs.MemFS
	// flushed is the LSN that the last completed Flush returned before the
	// crash.  the engine that opens after the crash must contain it.
	flushed uint64
	// started is the LSN of the last Apply that started before the crash.
	// the engine that opens after the crash cannot be past it.
	started uint64
	// created is false when the crash is before the first Open returned.
	created bool
	// hooked is true when the crash is before a file operation of Pebble.
	hooked bool
	where  string
}

// crashRecorder takes crash clones of one MemFS.  the test and the file
// system hooks call it from different goroutines.
type crashRecorder struct {
	mem     *vfs.MemFS
	flushed atomic.Uint64
	started atomic.Uint64
	created atomic.Bool

	mu  sync.Mutex
	rng *rand.Rand
	// onIO takes a clone before one in period file operations, and at most
	// limit clones.
	period int
	limit  int
	points []crashPoint
}

func (c *crashRecorder) crash(where string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.crashLocked(where, false)
}

func (c *crashRecorder) crashLocked(where string, hooked bool) {
	// with 0 the clone has only synced data.  with more, it also has a
	// random part of the data that was written and not synced.
	cfg := vfs.CrashCloneCfg{
		UnsyncedDataPercent: []int{0, 0, 50, 100}[c.rng.IntN(4)],
		RNG:                 c.rng,
	}
	flushed := c.flushed.Load()
	created := c.created.Load()
	fs := c.mem.CrashClone(cfg)
	c.points = append(c.points, crashPoint{
		fs:      fs,
		flushed: flushed,
		started: c.started.Load(),
		created: created,
		hooked:  hooked,
		where:   where,
	})
}

// onIO is called before every write, sync, create, link, rename and remove
// that Pebble does.  it takes a crash clone before some of them, so crashes
// land in the middle of a flush, a compaction and a manifest update.
func (c *crashRecorder) onIO(op string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.limit == 0 || c.rng.IntN(c.period) != 0 {
		return
	}
	c.limit--
	c.crashLocked("before "+op, true)
}

// hookFS calls onIO before each operation that changes the file system.
type hookFS struct {
	vfs.FS
	onIO func(op string)
}

func (h *hookFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	h.onIO("create " + name)
	f, err := h.FS.Create(name, category)
	if err != nil {
		return nil, err
	}
	return &hookFile{
		File: f,
		fs:   h,
		name: name,
	}, nil
}

func (h *hookFS) OpenDir(name string) (vfs.File, error) {
	f, err := h.FS.OpenDir(name)
	if err != nil {
		return nil, err
	}
	return &hookFile{
		File: f,
		fs:   h,
		name: name,
	}, nil
}

func (h *hookFS) Link(oldname, newname string) error {
	h.onIO("link " + newname)
	return h.FS.Link(oldname, newname)
}

func (h *hookFS) Rename(oldname, newname string) error {
	h.onIO("rename " + newname)
	return h.FS.Rename(oldname, newname)
}

func (h *hookFS) Remove(name string) error {
	h.onIO("remove " + name)
	return h.FS.Remove(name)
}

type hookFile struct {
	vfs.File
	fs   *hookFS
	name string
}

func (f *hookFile) Write(p []byte) (int, error) {
	f.fs.onIO("write " + f.name)
	return f.File.Write(p)
}

func (f *hookFile) Sync() error {
	f.fs.onIO("sync " + f.name)
	return f.File.Sync()
}

func (f *hookFile) SyncData() error {
	f.fs.onIO("sync " + f.name)
	return f.File.SyncData()
}

func (f *hookFile) SyncTo(length int64) (bool, error) {
	f.fs.onIO("sync " + f.name)
	return f.File.SyncTo(length)
}

// TestCrash applies a stream with a Flush at random points and takes crash
// clones of the file system between Apply and Flush, after Flush, and before
// random file operations of Pebble.  for each clone it opens an engine and
// checks that
//
//   - the applied LSN is not below the LSN of the last completed Flush and
//     not above the last Apply that started,
//   - the state is the reference with every Apply up to that applied LSN and
//     none after it,
//   - after a replay of the stream from that LSN, the state is the reference
//     with the whole stream, and it is still that after a flush and a second
//     crash.
func TestCrash(t *testing.T) {
	const seeds = 120
	cache := testCache(t)
	var checked, hooked, unopenable atomic.Int64
	t.Run("seeds", func(t *testing.T) {
		for seed := uint64(1); seed <= seeds; seed++ {
			t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
				t.Parallel()
				rng := rand.New(rand.NewPCG(seed, 99))
				rec, opts := newCrashRecorder(seed, rng, cache)
				gen := newStreamGen(seed, 96<<10)
				recs := gen.stream(100)

				eng := mustOpen(t, opts)
				rec.created.Store(true)
				for _, r := range recs {
					rec.started.Store(r.lsn)
					require.NoError(t, eng.Apply(r.muts, r.lsn))
					if rng.IntN(12) == 0 {
						rec.crash("after Apply")
					}
					if rng.IntN(8) == 0 {
						lsn, err := eng.Flush()
						require.NoError(t, err)
						require.Equal(t, r.lsn, lsn)
						rec.flushed.Store(lsn)
						if rng.IntN(2) == 0 {
							rec.crash("after Flush")
						}
					}
				}
				rec.crash("at the end")
				require.NoError(t, eng.Close())

				n, h, u := checkCrashPoints(t, rec, opts, recs, gen.keys, rng)
				checked.Add(int64(n))
				hooked.Add(int64(h))
				unopenable.Add(int64(u))
			})
		}
	})
	t.Logf("checked %d crash points, %d of them before a file operation of Pebble, %d in a first Open that left a directory Pebble did not open",
		checked.Load(), hooked.Load(), unopenable.Load())
	require.Greater(t, hooked.Load(), int64(3*seeds), "too few crash points inside flushes")
}

// TestCrashFlushDuringApply runs Flush while another goroutine applies the
// stream, and takes a crash clone right after each Flush returns.  the LSN
// that Flush returned must be in the clone.
func TestCrashFlushDuringApply(t *testing.T) {
	const seeds = 60
	cache := testCache(t)
	var checked atomic.Int64
	t.Run("seeds", func(t *testing.T) {
		for seed := uint64(1); seed <= seeds; seed++ {
			t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
				t.Parallel()
				rng := rand.New(rand.NewPCG(seed, 199))
				rec, opts := newCrashRecorder(seed, rng, cache)
				gen := newStreamGen(seed, 96<<10)
				recs := gen.stream(300)

				eng := mustOpen(t, opts)
				rec.created.Store(true)
				done := make(chan error, 1)
				go func() {
					for _, r := range recs {
						rec.started.Store(r.lsn)
						if err := eng.Apply(r.muts, r.lsn); err != nil {
							done <- err
							return
						}
					}
					done <- nil
				}()

				applying := true
				for flushes := 0; applying; flushes++ {
					select {
					case err := <-done:
						require.NoError(t, err)
						applying = false
					default:
					}
					lsn, err := eng.Flush()
					require.NoError(t, err)
					require.GreaterOrEqual(t, lsn, rec.flushed.Load())
					rec.flushed.Store(lsn)
					if flushes < 8 || !applying {
						rec.crash("after Flush during Apply")
					}
				}
				require.Equal(t, recs[len(recs)-1].lsn, rec.flushed.Load())
				require.NoError(t, eng.Close())

				n, _, _ := checkCrashPoints(t, rec, opts, recs, gen.keys, rng)
				checked.Add(int64(n))
			})
		}
	})
	t.Logf("checked %d crash points", checked.Load())
}

func newCrashRecorder(seed uint64, rng *rand.Rand, cache *pebble.Cache) (*crashRecorder, Options) {
	mem := vfs.NewCrashableMem()
	rec := &crashRecorder{
		mem:    mem,
		rng:    rand.New(rand.NewPCG(seed, 100)),
		period: []int{3, 10, 40, 150}[rng.IntN(4)],
		limit:  6,
	}
	opts := Options{
		Dir: "shard",
		FS: &hookFS{
			FS:   mem,
			onIO: rec.onIO,
		},
		Cache:                  cache,
		MemTableBytes:          uint64(64<<10) << rng.IntN(3),
		DisableValueSeparation: seed%2 == 0,
	}
	return rec, opts
}

// checkCrashPoints opens an engine on every crash clone of rec and checks it
// against the stream.  it returns the number of clones, how many of them are
// from before a file operation of Pebble, and how many Pebble did not open
// because the crash was before the first Open returned.
func checkCrashPoints(
	t *testing.T, rec *crashRecorder, opts Options, recs []batchRec, keys []kvstore.Key, rng *rand.Rand,
) (points, hooked, unopenable int) {
	rec.mu.Lock()
	crashes := rec.points
	rec.points = nil
	rec.limit = 0
	rec.mu.Unlock()

	full := refAt(t, recs, recs[len(recs)-1].lsn)
	for i, cp := range crashes {
		if cp.hooked {
			hooked++
		}
		ctx := fmt.Sprintf("crash %d %s, flushed %d, started %d", i, cp.where, cp.flushed, cp.started)
		opts.FS = cp.fs
		e, err := Open(opts)
		if err != nil && !cp.created {
			// KNOWN LIMITATION: a crash before the first Open returns can
			// leave a directory that Pebble does not open.  no Apply ran
			// before that crash, so the directory has no data to lose.
			unopenable++
			require.NoError(t, cp.fs.RemoveAll(opts.Dir), ctx)
			e, err = Open(opts)
		}
		require.NoError(t, err, ctx)

		applied := e.AppliedLSN()
		require.GreaterOrEqual(t, applied, cp.flushed, ctx)
		require.LessOrEqual(t, applied, cp.started, ctx)
		at := refAt(t, recs, applied)
		require.Equal(t, at.AppliedLSN(), applied, "the applied LSN is not the LSN of an Apply, %s", ctx)
		requireSameState(t, e, at, keys, 1+rng.IntN(20))

		for _, r := range recs {
			if r.lsn > applied {
				require.NoError(t, e.Apply(r.muts, r.lsn), ctx)
			}
		}
		requireSameState(t, e, full, keys, 1+rng.IntN(20))
		lsn, err := e.Flush()
		require.NoError(t, err, ctx)
		require.Equal(t, full.AppliedLSN(), lsn, ctx)
		again := cp.fs.CrashClone(vfs.CrashCloneCfg{})
		require.NoError(t, e.Close(), ctx)

		opts.FS = again
		e, err = Open(opts)
		require.NoError(t, err, ctx)
		requireSameState(t, e, full, keys, 1+rng.IntN(20))
		require.NoError(t, e.Close(), ctx)
	}
	return len(crashes), hooked, unopenable
}

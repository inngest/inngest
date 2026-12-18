package kvpebble

import (
	"fmt"
	"io"
	"math/rand/v2"
	"regexp"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/pebblecompaction"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/stretchr/testify/require"
)

// checkpointFile matches every file name that the doc comment of Checkpoint
// lists.
var checkpointFile = regexp.MustCompile(
	`^(\d{6}\.sst|\d{6}\.blob|\d{6}\.log|MANIFEST-\d{6}|marker\.manifest\.\d{6}\.MANIFEST-\d{6}|marker\.format-version\.\d{6}\.\d{3}|OPTIONS-\d{6})$`)

func TestCheckpoint(t *testing.T) {
	fs := vfs.NewMem()
	scheduler := pebblecompaction.New(1, 0)
	e := memEngine(t, Options{
		FS:          fs,
		Compactions: scheduler,
	})
	a := mustKey(t, 1, kvstore.KindValue, "ns", "a")
	b := mustKey(t, 1, kvstore.KindValue, "ns", "b")
	// big goes to a blob file.
	big := make([]byte, 2*valueSeparationMinBytes)
	require.NoError(t, e.Apply([]kvengine.Mutation{put(a, 1, []byte("one"))}, 1))
	_, err := e.Flush()
	require.NoError(t, err)
	// this Apply is in the memtable only.  Checkpoint flushes it.
	require.NoError(t, e.Apply([]kvengine.Mutation{put(b, 1, big)}, 2))

	lsn, err := e.Checkpoint("ckpt")
	require.NoError(t, err)
	require.EqualValues(t, 2, lsn)

	names, err := fs.List("ckpt")
	require.NoError(t, err)
	sort.Strings(names)
	kinds := make(map[string]int)
	for _, name := range names {
		require.Regexp(t, checkpointFile, name)
		switch {
		case regexp.MustCompile(`\.sst$`).MatchString(name):
			kinds["sst"]++
		case regexp.MustCompile(`\.blob$`).MatchString(name):
			kinds["blob"]++
		case regexp.MustCompile(`\.log$`).MatchString(name):
			kinds["log"]++
			info, err := fs.Stat(fs.PathJoin("ckpt", name))
			require.NoError(t, err)
			require.Zero(t, info.Size(), "the WAL file of Pebble is not empty")
		case regexp.MustCompile(`^MANIFEST-`).MatchString(name):
			kinds["manifest"]++
		case regexp.MustCompile(`^marker\.manifest\.`).MatchString(name):
			kinds["manifest marker"]++
		case regexp.MustCompile(`^marker\.format-version\.`).MatchString(name):
			kinds["format marker"]++
		case regexp.MustCompile(`^OPTIONS-`).MatchString(name):
			kinds["options"]++
			f, err := fs.Open(fs.PathJoin("ckpt", name))
			require.NoError(t, err)
			data, err := io.ReadAll(f)
			require.NoError(t, f.Close())
			require.NoError(t, err)
			var opts pebble.Options
			require.NoError(t, opts.Parse(string(data), nil))
			lower, upper := opts.CompactionConcurrencyRange()
			require.Equal(t, 1, lower)
			require.Equal(t, 2, upper)
			require.Equal(t, 32<<20, DefaultMemTableBytes)
			require.Equal(t, 3, DefaultMemTableStopWritesThreshold)
			require.Equal(t, int(e.l0StopWritesThreshold), opts.L0StopWritesThreshold)
			require.Equal(t, DefaultMemTableStopWritesThreshold, opts.MemTableStopWritesThreshold)
		}
	}
	// Pebble can merge the two SST files before the checkpoint links them.
	require.Contains(t, []int{1, 2}, kinds["sst"])
	delete(kinds, "sst")
	require.Equal(t, map[string]int{
		"blob":            1,
		"log":             1,
		"manifest":        1,
		"manifest marker": 1,
		"format marker":   1,
		"options":         1,
	}, kinds, "files %v", names)

	// the engine goes on after the checkpoint and does not change it.
	require.NoError(t, e.Apply([]kvengine.Mutation{
		put(a, 2, []byte("two")),
		{
			Op:  kvengine.OpDelete,
			Key: b,
		},
	}, 3))
	_, err = e.Flush()
	require.NoError(t, err)

	c, err := OpenCheckpoint(Options{
		Dir:         "ckpt",
		FS:          fs,
		Compactions: scheduler,
	})
	require.NoError(t, err)
	require.Equal(t, 2, scheduler.Stats().RegisteredDBs)
	require.EqualValues(t, 2, c.AppliedLSN())
	m, v, ok, err := c.Get(a)
	require.NoError(t, err)
	require.True(t, ok)
	require.EqualValues(t, 1, m.Version)
	require.Equal(t, []byte("one"), v.Bytes)
	v.Release()
	_, v, ok, err = c.Get(b)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, big, v.Bytes)
	v.Release()

	// an engine from a checkpoint takes the stream from its applied LSN.
	require.NoError(t, c.Apply([]kvengine.Mutation{put(a, 2, []byte("two"))}, 3))
	require.NoError(t, c.Close())
	require.Equal(t, 1, scheduler.Stats().RegisteredDBs)

	t.Run("the directory exists", func(t *testing.T) {
		_, err := e.Checkpoint("ckpt")
		require.Error(t, err)
	})
	t.Run("open of a directory with no database", func(t *testing.T) {
		_, err := OpenCheckpoint(Options{
			Dir: "missing",
			FS:  fs,
		})
		require.Error(t, err)
		// Open makes an empty database in the same directory.
		made := mustOpen(t, Options{
			Dir: "missing",
			FS:  fs,
		})
		require.NoError(t, made.Close())
	})
	t.Run("an empty engine", func(t *testing.T) {
		empty := memEngine(t, Options{
			FS:  fs,
			Dir: "empty",
		})
		lsn, err := empty.Checkpoint("ckpt-empty")
		require.NoError(t, err)
		require.Zero(t, lsn)
		c, err := OpenCheckpoint(Options{
			Dir: "ckpt-empty",
			FS:  fs,
		})
		require.NoError(t, err)
		require.Zero(t, c.AppliedLSN())
		require.NoError(t, c.Close())
	})
}

// TestCheckpointDuringApply takes checkpoints while another goroutine
// applies the stream.  each checkpoint must contain every Apply up to the
// LSN that Checkpoint returned and none after it.  half of the seeds use the
// file system of the operating system, where the sstables are hard links.
func TestCheckpointDuringApply(t *testing.T) {
	const seeds = 40
	cache := testCache(t)
	for seed := uint64(1); seed <= seeds; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewPCG(seed, 299))
			var fs vfs.FS = vfs.NewMem()
			root := ""
			if seed%2 == 0 {
				fs = vfs.Default
				root = t.TempDir()
			}
			opts := Options{
				Dir:                    fs.PathJoin(root, "shard"),
				FS:                     fs,
				Cache:                  cache,
				MemTableBytes:          uint64(64<<10) << rng.IntN(3),
				DisableValueSeparation: seed%4 < 2,
			}
			gen := newStreamGen(seed, 96<<10)
			recs := gen.stream(300)
			eng := mustOpen(t, opts)
			defer func() {
				require.NoError(t, eng.Close())
			}()

			var started atomic.Uint64
			done := make(chan error, 1)
			go func() {
				for _, r := range recs {
					started.Store(r.lsn)
					if err := eng.Apply(r.muts, r.lsn); err != nil {
						done <- err
						return
					}
				}
				done <- nil
			}()

			type checkpoint struct {
				dir string
				lsn uint64
			}
			var taken []checkpoint
			applying := true
			for i := 0; applying; i++ {
				select {
				case err := <-done:
					require.NoError(t, err)
					applying = false
				default:
				}
				if i >= 6 && applying {
					// the rest of the stream runs with no checkpoint.
					require.NoError(t, <-done)
					applying = false
				}
				before := eng.AppliedLSN()
				dir := fs.PathJoin(root, fmt.Sprintf("ckpt-%d", i))
				lsn, err := eng.Checkpoint(dir)
				require.NoError(t, err)
				require.GreaterOrEqual(t, lsn, before)
				require.LessOrEqual(t, lsn, started.Load())
				taken = append(taken, checkpoint{
					dir: dir,
					lsn: lsn,
				})
			}
			last := recs[len(recs)-1].lsn
			require.Equal(t, last, taken[len(taken)-1].lsn)

			for _, c := range taken {
				copts := opts
				copts.Dir = c.dir
				ce, err := OpenCheckpoint(copts)
				require.NoError(t, err)
				require.Equal(t, c.lsn, ce.AppliedLSN(), "checkpoint %s", c.dir)
				requireSameState(t, ce, refAt(t, recs, c.lsn), gen.keys, 1+rng.IntN(20))
				require.NoError(t, ce.Close())
			}
			// the engine itself still contains the whole stream.
			requireSameState(t, eng, refAt(t, recs, last), gen.keys, 1+rng.IntN(20))
		})
	}
}

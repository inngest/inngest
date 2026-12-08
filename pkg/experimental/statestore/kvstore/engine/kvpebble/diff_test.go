package kvpebble

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/stretchr/testify/require"
)

// TestDifferential applies the same random stream to this engine and to the
// memory engine of package kvstore, and compares every key, a scan and the
// applied LSN.  the memtable is small, so the stream goes through flushes,
// compactions and batches that Pebble does not copy into the memtable.
func TestDifferential(t *testing.T) {
	const seeds = 240
	cache := testCache(t)
	for seed := uint64(1); seed <= seeds; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewPCG(seed, 77))
			opts := Options{
				Dir:                    "shard",
				FS:                     vfs.NewMem(),
				Cache:                  cache,
				MemTableBytes:          uint64(64<<10) << rng.IntN(4),
				DisableValueSeparation: seed%2 == 0,
			}
			gen := newStreamGen(seed, 96<<10)
			recs := gen.stream(120)
			ref := kvengine.NewMemEngine()
			eng := mustOpen(t, opts)
			defer func() {
				require.NoError(t, eng.Close())
			}()

			for i, rec := range recs {
				require.NoError(t, ref.Apply(rec.muts, rec.lsn))
				require.NoError(t, eng.Apply(rec.muts, rec.lsn))
				require.Equal(t, rec.lsn, eng.AppliedLSN())

				switch p := rng.IntN(100); {
				case p < 10:
					lsn, err := eng.Flush()
					require.NoError(t, err)
					require.Equal(t, rec.lsn, lsn)
				case p < 14:
					// a clean stop.  everything is flushed first, so the
					// engine that opens next contains the whole stream.
					_, err := eng.Flush()
					require.NoError(t, err)
					require.NoError(t, eng.Close())
					eng = mustOpen(t, opts)
				case p < 22:
					requireSameState(t, eng, ref, gen.keys, 1+rng.IntN(20))
				}
				if i == len(recs)-1 {
					requireSameState(t, eng, ref, gen.keys, 1+rng.IntN(20))
				}
			}
		})
	}
}

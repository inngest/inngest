package kvpebble

import (
	"fmt"
	"sync"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/stretchr/testify/require"
)

func TestCompactionStats(t *testing.T) {
	t.Run("OpenWritesFlushAndClose", func(t *testing.T) {
		var nilEng *Engine
		require.Equal(t, PebbleCompactionStats{}, nilEng.CompactionStats())

		eng, err := Open(Options{
			Dir:           "/kv-compaction-stats",
			FS:            vfs.NewMem(),
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, err)

		initial := eng.CompactionStats()
		require.GreaterOrEqual(t, initial.InProgressBytes, int64(0))
		require.GreaterOrEqual(t, initial.NumInProgress, int64(0))
		require.GreaterOrEqual(t, initial.L0Files, int64(0))
		require.GreaterOrEqual(t, initial.L0Sublevels, int32(0))
		require.GreaterOrEqual(t, initial.L0Bytes, int64(0))

		var tenant [32]byte
		tenant[0] = 7
		payload := make([]byte, 4096)
		for i := range payload {
			payload[i] = byte(i)
		}

		var lsn uint64
		// Perform 2 overlapping flushes (< Pebble's default L0CompactionThreshold
		// of 4 and well below LBaseMaxBytes) so flushed SSTs remain in L0 with
		// deterministic non-zero L0Files, L0Bytes, and L0Sublevels.
		for flushRound := 0; flushRound < 2; flushRound++ {
			muts := make([]kvengine.Mutation, 0, 16)
			for i := 0; i < 16; i++ {
				k, kErr := kvstore.NewKey(tenant, kvstore.KindValue, "ns", fmt.Sprintf("k-%d", i))
				require.NoError(t, kErr)
				muts = append(muts, kvengine.Mutation{
					Op:    kvengine.OpPut,
					Key:   k,
					Meta:  kvstore.Meta{Version: uint64(flushRound + 1), ValueLen: uint32(len(payload))},
					Value: payload,
				})
			}
			lsn++
			require.NoError(t, eng.Apply(muts, lsn))
			flushedLSN, fErr := eng.Flush()
			require.NoError(t, fErr)
			require.GreaterOrEqual(t, flushedLSN, lsn)
		}

		after := eng.CompactionStats()
		require.GreaterOrEqual(t, after.InProgressBytes, int64(0))
		require.GreaterOrEqual(t, after.NumInProgress, int64(0))
		require.GreaterOrEqual(t, after.L0Files, int64(2), "2 overlapping flushes below L0CompactionThreshold must stay in L0")
		require.GreaterOrEqual(t, after.L0Sublevels, int32(2), "overlapping L0 tables must form at least 2 sublevels")
		require.Greater(t, after.L0Bytes, int64(0), "L0Bytes must reflect flushed SST bytes")

		require.NoError(t, eng.Close())
		require.Equal(t, PebbleCompactionStats{}, eng.CompactionStats())
	})

	t.Run("ConcurrentCompactionStatsWithClose", func(t *testing.T) {
		eng, err := Open(Options{
			Dir:           "/kv-compaction-race",
			FS:            vfs.NewMem(),
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, err)

		var tenant [32]byte
		tenant[0] = 9
		k, err := kvstore.NewKey(tenant, kvstore.KindValue, "ns", "race-key")
		require.NoError(t, err)
		require.NoError(t, eng.Apply([]kvengine.Mutation{{
			Op:    kvengine.OpPut,
			Key:   k,
			Meta:  kvstore.Meta{Version: 1, ValueLen: 64},
			Value: make([]byte, 64),
		}}, 1))
		_, err = eng.Flush()
		require.NoError(t, err)

		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				for j := 0; j < 200; j++ {
					cs := eng.CompactionStats()
					if cs.InProgressBytes < 0 || cs.NumInProgress < 0 || cs.L0Files < 0 || cs.L0Sublevels < 0 || cs.L0Bytes < 0 {
						t.Errorf("negative compaction stats: %+v", cs)
						return
					}
				}
			}()
		}
		close(start)
		require.NoError(t, eng.Close())
		wg.Wait()

		require.Equal(t, PebbleCompactionStats{}, eng.CompactionStats())
	})
}

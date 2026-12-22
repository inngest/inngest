package shard

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestWriteAndReadKeptAlignedIO(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(4096))
	fs.SetRequireAlignedIO(4096)

	want := KeptData{
		Reason:        "records are missing before the WAL replay start",
		SavedAt:       time.Unix(1_700_000_000, 0).UTC(),
		LastTerm:      3,
		CommittedLSN:  42,
		DurableLSN:    45,
		CheckpointLSN: 30,
		Partitions:    map[string]uint64{"1001": 30},
		FirstWALLSN:   35,
		GapStart:      31,
		GapEnd:        34,
	}
	require.NoError(t, writeKept(fs, want))

	f, err := fs.Open(keptFile)
	require.NoError(t, err)
	sz, err := f.Size()
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Equal(t, int64(4096), sz)

	raw, err := readKeptFile(fs)
	require.NoError(t, err)
	var got KeptData
	require.NoError(t, json.Unmarshal(raw, &got))
	require.Equal(t, want, got)
}

// Regression test for P1-2: copyWALLocked must succeed when earlier segments
// remain retained (not reclaimed) after a term-bumping AppendShardTruncate:
// (a) at tail (no subsequent records), and (b) followed by RecTermBarrier.
func TestCopyWALAfterTermBumpingTruncate(t *testing.T) {
	for _, withBarrier := range []bool{false, true} {
		name := "at_tail"
		if withBarrier {
			name = "followed_by_term_barrier"
		}
		t.Run(name, func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(4101))
			keepFS := sim.NewSimFS(sim.NewRand(4102))

			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			defer func() { _ = w.Close() }()

			const sid uint32 = 42
			// Append LSN 1..3 in term 1 (earlier segments remain retained).
			for i := range 3 {
				_, err := w.Append(wal.Record{
					Type:    wal.RecRunOp,
					ShardID: sid,
					Term:    1,
					Payload: fmt.Appendf(nil, "k=%d", i),
				})
				require.NoError(t, err)
			}
			st3, ok := w.ShardState(sid)
			require.True(t, ok)
			require.Equal(t, uint64(3), st3.DurableLSN)

			// Append LSN 4..5 in term 1, then truncate back to LSN 3 bumping LastTerm 1 -> 2.
			for i := range 2 {
				_, err := w.Append(wal.Record{
					Type:    wal.RecRunOp,
					ShardID: sid,
					Term:    1,
					Payload: fmt.Appendf(nil, "fork=%d", i),
				})
				require.NoError(t, err)
			}
			require.NoError(t, w.AppendShardTruncate(sid, 2, st3.DurableLSN, st3.PrefixHash))

			if withBarrier {
				// Follow with RecTermBarrier(Term: 3, PrevTerm: 2, PrevLSN: 3).
				_, err := w.AppendTermBarrier(sid, 3, 2, st3.DurableLSN)
				require.NoError(t, err)
			}

			wantSt, ok := w.ShardState(sid)
			require.True(t, ok)

			rt := &Runtime{
				shardID: sid,
				wal:     w,
				clock:   clk,
			}
			first, err := rt.copyWALLocked(keepFS, wantSt)
			require.NoError(t, err)
			require.Equal(t, uint64(1), first)

			// Reopen the private WAL from keepFS and confirm exact ShardState parity.
			privWAL, err := wal.Open(keepFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			defer func() { _ = privWAL.Close() }()
			gotSt, ok := privWAL.ShardState(sid)
			require.True(t, ok)
			require.Equal(t, wantSt, gotSt)
		})
	}
}

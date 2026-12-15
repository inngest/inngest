package engine

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// a run shard loses one WAL segment file from disk while its cold files keep
// runs from that segment.  startup must not serve the cold runs, because the
// WAL cannot replay the history around them.  when the first or the last
// segment is lost, the shard must ask for a snapshot.  when a segment between
// two others is lost, New fails with wal.ErrCorruptSegment and the shard does
// not open.
func TestRunWALSegmentLossNeedsCatchup(t *testing.T) {
	cases := []struct {
		name      string
		lost      func(segs []string) string
		openFails bool
	}{
		{
			name: "first_segment",
			lost: func(segs []string) string { return segs[0] },
		},
		{
			name: "last_segment",
			lost: func(segs []string) string { return segs[len(segs)-1] },
		},
		{
			name:      "middle_segment",
			lost:      func(segs []string) string { return segs[len(segs)/2] },
			openFails: true,
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			seed := uint64(7300 + 10*i)
			clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(seed))
			coldFS := sim.NewSimFS(sim.NewRand(seed + 1))
			tryOpen := func(w *sim.SimFS) (*Engine, error) {
				return New(
					WithShardID(73),
					WithClock(clk),
					WithWALStore(w, wal.WithSegmentBytes(4<<10)),
					WithColdStore(coldFS),
					WithKeyTTL(time.Hour),
					WithArenaBytes(4<<20),
				)
			}
			open := func(w *sim.SimFS) *Engine {
				eng, err := tryOpen(w)
				require.NoError(t, err)
				return eng
			}

			eng := open(walFS)
			body := strings.Repeat("x", 600)
			var runs []uint64
			for s := uint64(7300); s < 7340; s++ {
				_, err := eng.CreateRecord(ctx, makeFenceTestCreateState(makeFenceTestRunID(s), body))
				require.NoError(t, err)
				runs = append(runs, s)
			}
			for _, s := range runs {
				require.NoError(t, eng.FlushRun(makeFenceTestRunID(s)))
			}
			require.NoError(t, eng.SealActiveColdBlock())
			require.NoError(t, eng.Close())

			var segs []string
			for name := range walFS.DurableSnapshot() {
				if strings.HasPrefix(name, "wal-") && strings.HasSuffix(name, ".seg") {
					segs = append(segs, name)
				}
			}
			sort.Strings(segs)
			require.GreaterOrEqual(t, len(segs), 3, "the test needs several WAL segments")
			lost := tc.lost(segs)
			lostWAL := copySimFSForCutTest(t, walFS, seed+2, func(name string) bool { return name == lost })

			if tc.openFails {
				eng, err := tryOpen(lostWAL)
				if err == nil {
					_ = eng.Close()
				}
				require.True(t, errors.Is(err, wal.ErrCorruptSegment), "open after WAL segment %s was lost returned %v", lost, err)
				return
			}
			reopened := open(lostWAL)
			defer func() { _ = reopened.Close() }()
			require.True(t, reopened.NeedsCatchup(), "the shard kept cold runs after WAL segment %s was lost", lost)
			for _, s := range []uint64{runs[0], runs[len(runs)-1]} {
				ok, _ := reopened.RecordExists(ctx, makeFenceTestRunID(s))
				require.False(t, ok, "run %d is readable after WAL segment %s was lost", s, lost)
			}
		})
	}
}

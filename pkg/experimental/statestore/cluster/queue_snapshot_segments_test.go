package cluster

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// TestPinnedColdFiles checks that a snapshot fails when a pinned segment is
// gone or is open with records, and that it leaves out an empty open segment.
func TestPinnedColdFiles(t *testing.T) {
	segs := []coldlog.SegmentInfo{
		{SegmentID: 1, Sealed: true, FileSize: 4096, FullFileCRC32C: 11},
		{SegmentID: 2, Sealed: true, FileSize: 8192, FullFileCRC32C: 22},
		{SegmentID: 3},
		{SegmentID: 5, RecordCount: 1},
	}
	files, err := pinnedColdFiles(5, []uint64{2, 3}, segs)
	require.NoError(t, err)
	require.Equal(t, []qGroupSnapColdFile{{
		SegID:    2,
		FileSize: 8192,
		Checksum: 22,
		FileName: "part-5-seg-000002.dat",
	}}, files)

	_, err = pinnedColdFiles(5, []uint64{1, 4}, segs)
	require.ErrorIs(t, err, coldlog.ErrSegmentNotFound)
	_, err = pinnedColdFiles(5, []uint64{1, 5}, segs)
	require.ErrorIs(t, err, ErrCatchupAborted)
}

// TestQueueGroupSnapshotDuringColdEnqueuesAndGC pins snapshots while cold
// enqueues open new segments and GC removes old ones.  none of these may fail
// a snapshot.
func TestQueueGroupSnapshotDuringColdEnqueuesAndGC(t *testing.T) {
	ctx := t.Context()
	clk := sim.NewSimClock(time.Unix(1_766_900_000, 0))
	node := openTestQGroupNode(t, 933, "pin", clk, nil, testQGroupOpts{
		directColdLeadMS:   60_000,
		coldLogSegmentSize: 8 << 10,
	})
	defer node.close()
	g := node.group
	require.NoError(t, g.InitPartition(ctx, 1, 1))
	g.MarkCPActivated(1, 1)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := range 3 {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				// the clock does not advance, so a cancelled pointer refuses
				// each later job.  each batch uses its own pointer.
				ptr := makeTestPtr(byte(w+1), 1)
				ptr.KeyHash = uint64(i/20)*3 + uint64(w)
				req := makeTestEnqueueReq(ptr, fmt.Sprintf("job-%d-%d", w, i), clk.NowMS()+600_000, make([]byte, 1024))
				req.GroupID = makeTestGroup(byte(w + 1))
				if _, err := g.Enqueue(ctx, 1, 1, req); err != nil {
					t.Errorf("enqueue: %v", err)
					return
				}
				if i%20 == 19 {
					if err := g.CancelPointer(ctx, 1, 1, req.Pointer); err != nil {
						t.Errorf("cancel: %v", err)
						return
					}
				}
			}
		})
	}
	var deleted atomic.Int64
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			st, err := g.RunColdGC(ctx, 0)
			if err != nil {
				t.Errorf("gc: %v", err)
				return
			}
			deleted.Add(int64(st.RecycledSegments))
		}
	})
	pins, files := 0, 0
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end) && (pins < 500 || files == 0 || deleted.Load() < 20); pins++ {
		_, _, _, release, err := g.PinSnapshotWithHandle(0)
		require.NoError(t, err)
		g.snap.mu.Lock()
		for _, pin := range g.snap.pinsByID {
			require.Len(t, pin.coldPins, 1)
			require.Len(t, pin.auxSegs, len(pin.coldPins[0].SegmentIDs()))
			files += len(pin.auxSegs)
		}
		g.snap.mu.Unlock()
		release()
	}
	close(stop)
	wg.Wait()
	t.Logf("%d snapshots contain %d segment files, and GC deleted %d segments", pins, files, deleted.Load())
	require.Positive(t, files)
	require.Positive(t, deleted.Load())
}

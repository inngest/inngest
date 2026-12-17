package engine

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func TestLeanClaimAfterWheelDefrag(t *testing.T) {
	runWheelStorm(t, 256, true)
}

func BenchmarkFollowerWheelStorm(b *testing.B) {
	for _, rewrite := range []bool{false, true} {
		b.Run(fmt.Sprintf("age_rewrite=%t", rewrite), func(b *testing.B) {
			var read int64
			for i := 0; i < b.N; i++ {
				read += runWheelStorm(b, 5120, rewrite)
			}
			b.ReportMetric(float64(read)/float64(b.N)/(1<<20), "MiB-read/storm")
		})
	}
}

func runWheelStorm(t testing.TB, n int, rewrite bool) int64 {
	ctx := t.Context()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 7, 0, 0, 0, time.UTC))

	openReplica := func(seed uint64) (*Table, *LocalLog, func()) {
		coldFS := sim.NewSimFS(sim.NewRand(seed))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		opts := coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true}
		if n < 5120 {
			opts.PromoteThresholdBytes = 64 << 10
		}
		cq, err := coldqueue.Open(opts)
		require.NoError(t, err)
		cIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           t.TempDir(),
			MemTableBytes: 1 << 20,
		})
		require.NoError(t, err)
		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:    1,
			Log:       log,
			Clock:     clk,
			Cold:      cq,
			ColdIndex: cIdx,
			MaxKHot:   4,
			MinKHot:   1,
		})
		require.NoError(t, err)
		log.BindTable(tbl)
		return tbl, log, func() { _ = tbl.Close(); _ = cIdx.Close(); _ = cq.Close() }
	}
	leader, log, closeLeader := openReplica(10101)
	defer closeLeader()
	follower, _, closeFollower := openReplica(10102)
	defer closeFollower()
	var replLSN uint64
	replicateToFollower := func() {
		for _, rec := range log.RecordsAfter(replLSN) {
			require.NoError(t, follower.AddReplicated(rec.LSN, rec.Payload))
			follower.AdvanceCommit(rec.LSN)
			follower.SetPersistedCommitLSN(rec.LSN)
			replLSN = rec.LSN
		}
	}

	assertInProgPayload := func(tbl *Table, key queue.ItemKey, tok uint64, wantID, wantCK, wantPL []byte) {
		t.Helper()
		ip, ok := tbl.inProg.Validate(key, tok)
		require.True(t, ok, "item %x must be leased with matching token", key)
		gotID, gotCK, gotPL, err := tbl.arena.ReadPackedItemCopy(ip.ArenaHandle, ip.EncodedLen)
		require.NoError(t, err)
		require.Equal(t, wantID, gotID)
		require.Equal(t, wantCK, gotCK)
		require.Equal(t, wantPL, gotPL)
	}

	now := clk.NowMS()

	ptr := makeTestPointerKey(1, 2, 3, 801, 1, 1, 1)
	type expect struct{ id, ck, payload []byte }
	want := map[queue.ItemKey]expect{}

	for i := range n {
		pl := bytes.Repeat([]byte{byte(i)}, 4096)
		id := []byte(fmt.Sprintf("probe-item-%05d", i))
		ck := []byte(fmt.Sprintf("ck-%d", i%7))
		r, err := leader.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr, GroupID: makeGroupIDWithTS(now, uint64(i+1)), ItemID: id, AtMS: now + 95000, ConstraintKeys: ck, Payload: pl})
		require.NoError(t, err)
		want[r.ItemIDHash] = expect{id, ck, pl}
	}
	replicateToFollower()
	require.NoError(t, follower.spillFutureUpTo(replLSN))
	require.NoError(t, follower.cold.FlushUpTo(ctx, 1, replLSN))
	require.Equal(t, int64(n), follower.Stats().ColdItemCount)
	// the follower can rewrite every block before the first claim reaches it.
	if rewrite {
		follower.defragAgeRewriteLSNWindow = 10
	}
	for range 3 {
		stats, err := follower.MaintainCold(ctx, now, 0, 0)
		require.NoError(t, err)
		require.Zero(t, stats.WheelItemsTrimmed)
	}
	before, d := follower.ColdReadStats()
	startBytes := follower.cold.Stats().BytesRead
	if rewrite {
		require.Positive(t, d.AgeRewrites)
		require.Equal(t, int64(n), d.HintsUpdated)
		require.Zero(t, d.Dropped)
	} else {
		require.Zero(t, d.HintsUpdated)
	}
	clk.Advance(96 * time.Second)
	for range 8 {
		_, err := leader.PromoteDue(ctx, clk.NowMS())
		require.NoError(t, err)
	}

	for len(want) > 0 {
		c, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptr, MaxItems: 32, OwnerID: [16]byte{1}})
		require.NoError(t, err)
		require.NotEmpty(t, c.Items)
		replicateToFollower()
		for _, ci := range c.Items {
			w, ok := want[ci.ItemIDHash]
			require.True(t, ok)
			assertInProgPayload(follower, ci.ItemIDHash, ci.LeaseToken, w.id, w.ck, w.payload)
			delete(want, ci.ItemIDHash)
		}
	}
	require.Equal(t, leader.RunTrackerDigest(), follower.RunTrackerDigest())
	after, _ := follower.ColdReadStats()
	if rewrite {
		require.Equal(t, before.WheelFallbackItems, after.WheelFallbackItems)
		require.Equal(t, before.StaleHints, after.StaleHints)
	}
	read := follower.cold.Stats().BytesRead - startBytes
	require.Less(t, read, int64(n)*128<<10)
	return read
}

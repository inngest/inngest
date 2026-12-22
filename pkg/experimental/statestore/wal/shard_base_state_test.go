package wal

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func rollToNextSegment(t *testing.T, w *WAL) {
	t.Helper()
	w.mu.RLock()
	startSegs := len(w.segments)
	w.mu.RUnlock()
	pad := make([]byte, 16*1024)
	for i := range pad {
		pad[i] = byte((i*31 + 17) ^ (i >> 3))
	}
	for range 32 {
		_, err := w.Append(Record{Type: RecCreateRun, ShardID: 999, Term: 1, Payload: pad})
		require.NoError(t, err)
		w.mu.RLock()
		curSegs := len(w.segments)
		w.mu.RUnlock()
		if curSegs > startSegs {
			return
		}
	}
	t.Fatalf("failed to roll WAL segment from %d segments", startSegs)
}

func copyShardTailToPrivateWAL(t *testing.T, src *WAL, clk *sim.SimClock, shardID uint32) (ShardState, *WAL) {
	t.Helper()
	st, ok := src.ShardState(shardID)
	require.True(t, ok)

	dstFS := sim.NewSimFS(sim.NewRand(777))
	var (
		dst   *WAL
		batch []Record
	)
	require.NoError(t, src.ReplayShardRange(shardID, 1, st.DurableLSN, func(rec Record) error {
		if dst == nil {
			base, err := src.ShardBaseState(shardID, rec.LSN)
			if err != nil {
				return err
			}
			dst, err = Open(dstFS, WithClock(clk), WithPerShardLSN(true))
			if err != nil {
				return err
			}
			if err := dst.AppendShardReset(shardID, base.LastTerm, base.DurableLSN, base.PrefixHash); err != nil {
				return err
			}
		}
		rec.Payload = bytes.Clone(rec.Payload)
		batch = append(batch, rec)
		return nil
	}))
	require.NotNil(t, dst)
	_, err := dst.AppendBatch(batch)
	require.NoError(t, err)
	got, ok := dst.ShardState(shardID)
	require.True(t, ok)
	return got, dst
}

func TestShardBaseStateAfterResetAndTruncate(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	const sid uint32 = 7

	t.Run("firstLSN_1_returns_zero_state", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(101))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
		require.NoError(t, err)
		defer w.Close()

		base, err := w.ShardBaseState(sid, 1)
		require.NoError(t, err)
		require.Equal(t, ShardState{ShardID: sid}, base)
	})

	t.Run("post_reset_skips_pre_reset_segment_headers", func(t *testing.T) {
		// Segment 1 has LSN 1..3 (old history, hash H3_old).
		// Segment 2 starts with header state (LSN=3, H3_old), then has a
		// RecShardReset to LSN=3 with a DIFFERENT PrefixHash (H3_new) and
		// appends LSN=4..5.
		// Segment 3 starts with header state (LSN=5, H5_new) and appends LSN=6.
		// ShardBaseState(sid, 4) MUST return H3_new (not segment 2's pre-reset
		// header H3_old!), and ShardBaseState(sid, 6) MUST return H5_new.
		fs := sim.NewSimFS(sim.NewRand(102))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithSegmentBytes(32*1024))
		require.NoError(t, err)
		defer w.Close()

		for i := range 3 {
			_, err := w.Append(Record{Type: RecCreateRun, ShardID: sid, Term: 1, Payload: fmt.Appendf(nil, "old-%d", i)})
			require.NoError(t, err)
		}
		oldSt, ok := w.ShardState(sid)
		require.True(t, ok)
		require.Equal(t, uint64(3), oldSt.DurableLSN)

		// Roll into segment 2 (its header records oldSt at LSN=3!).
		rollToNextSegment(t, w)

		const newHash uint64 = 0xDEADBEEF12345678
		require.NotEqual(t, oldSt.PrefixHash, newHash)
		require.NoError(t, w.AppendShardReset(sid, 2, 3, newHash))
		for i := range 2 {
			_, err := w.Append(Record{Type: RecCreateRun, ShardID: sid, Term: 2, Payload: fmt.Appendf(nil, "new-%d", i)})
			require.NoError(t, err)
		}
		midSt, ok := w.ShardState(sid)
		require.True(t, ok)
		require.Equal(t, uint64(5), midSt.DurableLSN)

		// Roll into segment 3 (its header records midSt at LSN=5!).
		rollToNextSegment(t, w)
		_, err = w.Append(Record{Type: RecCreateRun, ShardID: sid, Term: 2, Payload: []byte("lsn-6")})
		require.NoError(t, err)

		for _, reopen := range []bool{false, true} {
			if reopen {
				require.NoError(t, w.Close())
				w, err = Open(fs, WithClock(clk), WithPerShardLSN(true), WithSegmentBytes(32*1024))
				require.NoError(t, err)
			}
			base4, err := w.ShardBaseState(sid, 4)
			require.NoError(t, err)
			require.Equal(t, ShardState{
				ShardID:    sid,
				LastTerm:   2,
				DurableLSN: 3,
				PrefixHash: newHash,
			}, base4, "must return post-reset anchor, not pre-reset segment header (reopen=%v)", reopen)

			base6, err := w.ShardBaseState(sid, 6)
			require.NoError(t, err)
			require.Equal(t, midSt, base6, "must return post-reset segment 3 header (reopen=%v)", reopen)

			// Verify full private WAL copy reproduces exact ShardState!
			got, dst := copyShardTailToPrivateWAL(t, w, clk, sid)
			want, _ := w.ShardState(sid)
			require.Equal(t, want, got)
			require.NoError(t, dst.Close())
		}
	})

	t.Run("post_truncate_returns_truncate_target_over_stale_header", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(103))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithSegmentBytes(32*1024))
		require.NoError(t, err)
		defer w.Close()

		for i := range 3 {
			_, err := w.Append(Record{Type: RecCreateRun, ShardID: sid, Term: 1, Payload: fmt.Appendf(nil, "rec-%d", i)})
			require.NoError(t, err)
		}
		st3, ok := w.ShardState(sid)
		require.True(t, ok)
		require.Equal(t, uint64(3), st3.DurableLSN)

		// Roll into segment 2 (header has LSN=3, term=1), write LSN=4..5.
		rollToNextSegment(t, w)
		for i := range 2 {
			_, err := w.Append(Record{Type: RecCreateRun, ShardID: sid, Term: 1, Payload: fmt.Appendf(nil, "fork-%d", i)})
			require.NoError(t, err)
		}
		// Roll into segment 3, truncate back to LSN=3 with term=2, and write new LSN=4.
		rollToNextSegment(t, w)
		require.NoError(t, w.AppendShardTruncate(sid, 2, st3.DurableLSN, st3.PrefixHash))
		_, err = w.Append(Record{Type: RecCreateRun, ShardID: sid, Term: 2, Payload: []byte("new-4")})
		require.NoError(t, err)

		// Reclaim segment 1 so replay begins at LSN=4 in segment 3 (segment 2's
		// LSN=4..5 are truncated away, yet segment 2's header still lists term=1 at LSN=3).
		otherSt, _ := w.ShardState(999)
		require.NoError(t, w.WriteCheckpoints(map[uint32]uint64{
			sid: 4,
			999: otherSt.DurableLSN + 1,
		}))
		_, err = w.Reclaim(w.Checkpoint, 0)
		require.NoError(t, err)

		for _, reopen := range []bool{false, true} {
			if reopen {
				require.NoError(t, w.Close())
				w, err = Open(fs, WithClock(clk), WithPerShardLSN(true), WithSegmentBytes(32*1024))
				require.NoError(t, err)
			}
			base4, err := w.ShardBaseState(sid, 4)
			require.NoError(t, err)
			require.Equal(t, ShardState{
				ShardID:    sid,
				LastTerm:   2,
				DurableLSN: 3,
				PrefixHash: st3.PrefixHash,
			}, base4, "must prefer post-truncate target over older segment header (reopen=%v)", reopen)

			got, dst := copyShardTailToPrivateWAL(t, w, clk, sid)
			want, _ := w.ShardState(sid)
			require.Equal(t, want, got)
			require.NoError(t, dst.Close())
		}
	})

	t.Run("truncate_after_reset_uses_latest_state", func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(104))
		w, err := Open(fs, WithClock(clk), WithPerShardLSN(true))
		require.NoError(t, err)
		defer w.Close()

		const resetHash uint64 = 0xCAFEBABE00000001
		require.NoError(t, w.AppendShardReset(sid, 2, 10, resetHash))
		_, err = w.Append(Record{Type: RecCreateRun, ShardID: sid, Term: 2, Payload: []byte("old-11")})
		require.NoError(t, err)
		// Truncate back to reset LSN 10 with higher term 3.
		require.NoError(t, w.AppendShardTruncate(sid, 3, 10, resetHash))
		_, err = w.Append(Record{Type: RecCreateRun, ShardID: sid, Term: 3, Payload: []byte("new-11")})
		require.NoError(t, err)

		base11, err := w.ShardBaseState(sid, 11)
		require.NoError(t, err)
		require.Equal(t, ShardState{
			ShardID:    sid,
			LastTerm:   3,
			DurableLSN: 10,
			PrefixHash: resetHash,
		}, base11)

		got, dst := copyShardTailToPrivateWAL(t, w, clk, sid)
		want, _ := w.ShardState(sid)
		require.Equal(t, want, got)
		require.NoError(t, dst.Close())
	})

	t.Run("non_reclaimed_term_bumping_truncate_at_tail_and_before_term_barrier", func(t *testing.T) {
		for _, withBarrier := range []bool{false, true} {
			name := "at_tail"
			if withBarrier {
				name = "before_term_barrier"
			}
			t.Run(name, func(t *testing.T) {
				fs := sim.NewSimFS(sim.NewRand(105))
				w, err := Open(fs, WithClock(clk), WithPerShardLSN(true), WithSegmentBytes(32*1024))
				require.NoError(t, err)
				defer w.Close()

				// Write LSN 1..3 in term 1 and keep segment 1 retained (NOT reclaimed).
				for i := range 3 {
					_, err := w.Append(Record{Type: RecCreateRun, ShardID: sid, Term: 1, Payload: fmt.Appendf(nil, "rec-%d", i)})
					require.NoError(t, err)
				}
				st3, ok := w.ShardState(sid)
				require.True(t, ok)
				require.Equal(t, uint64(3), st3.DurableLSN)

				// Write uncommitted fork LSN 4..5 in term 1, then truncate back to LSN 3
				// bumping LastTerm from 1 -> 2.
				for i := range 2 {
					_, err := w.Append(Record{Type: RecCreateRun, ShardID: sid, Term: 1, Payload: fmt.Appendf(nil, "fork-%d", i)})
					require.NoError(t, err)
				}
				require.NoError(t, w.AppendShardTruncate(sid, 2, st3.DurableLSN, st3.PrefixHash))

				if withBarrier {
					// Append RecTermBarrier(Term: 3, PrevTerm: 2, PrevLSN: 3).
					_, err := w.AppendTermBarrier(sid, 3, 2, st3.DurableLSN)
					require.NoError(t, err)
				}

				want, ok := w.ShardState(sid)
				require.True(t, ok)

				// Replay from LSN 1 (non-reclaimed) skips RecShardTruncate; bridging
				// the term bump via AppendShardTruncate before RecTermBarrier / at tail
				// must reproduce exact ShardState.
				dstFS := sim.NewSimFS(sim.NewRand(778))
				var (
					dst   *WAL
					batch []Record
				)
				flush := func() {
					if len(batch) == 0 {
						return
					}
					_, aErr := dst.AppendBatch(batch)
					require.NoError(t, aErr)
					batch = batch[:0]
				}
				require.NoError(t, w.ReplayShardRange(sid, 1, want.DurableLSN, func(rec Record) error {
					if dst == nil {
						base, bErr := w.ShardBaseState(sid, rec.LSN)
						require.NoError(t, bErr)
						dst, bErr = Open(dstFS, WithClock(clk), WithPerShardLSN(true))
						require.NoError(t, bErr)
						require.NoError(t, dst.AppendShardReset(sid, base.LastTerm, base.DurableLSN, base.PrefixHash))
					}
					if rec.Type == RecTermBarrier && len(rec.Payload) > 0 {
						tb, dErr := DecodeTermBarrier(rec.Payload)
						require.NoError(t, dErr)
						flush()
						curDst, _ := dst.ShardState(sid)
						if tb.PrevTerm > curDst.LastTerm && tb.PrevLSN == curDst.DurableLSN {
							require.NoError(t, dst.AppendShardTruncate(sid, tb.PrevTerm, curDst.DurableLSN, curDst.PrefixHash))
						}
					}
					rec.Payload = bytes.Clone(rec.Payload)
					batch = append(batch, rec)
					return nil
				}))
				require.NotNil(t, dst)
				flush()
				got, _ := dst.ShardState(sid)
				if got.DurableLSN == want.DurableLSN && got.PrefixHash == want.PrefixHash && got.LastTerm < want.LastTerm {
					require.NoError(t, dst.AppendShardTruncate(sid, want.LastTerm, got.DurableLSN, got.PrefixHash))
					got, _ = dst.ShardState(sid)
				}
				require.Equal(t, want, got)
				require.NoError(t, dst.Close())
			})
		}
	})
}

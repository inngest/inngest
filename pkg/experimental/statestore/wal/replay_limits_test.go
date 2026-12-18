package wal_test

import (
	"context"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestReplayShardRangeLimitsAndCancellation(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(32))
	w, err := wal.Open(fs, wal.WithPerShardLSN(true), wal.WithLZ4(false))
	require.NoError(t, err)
	defer w.Close()

	// only the first and last segments contain shard 32.  the scan
	// must count the other shard's bytes inside each matching span.
	for _, shard := range []uint32{32, 1, 32} {
		rec := wal.Record{ShardID: shard, Type: wal.RecKVOp, Term: 1}
		_, err = w.AppendBatch([]wal.Record{rec, rec})
		require.NoError(t, err)
		_, err = w.Append(wal.Record{ShardID: 1, Type: wal.RecKVOp, Term: 1, Payload: make([]byte, 4096)})
		require.NoError(t, err)
		_, err = w.Append(rec)
		require.NoError(t, err)
		require.NoError(t, w.SealActiveSegment())
	}

	ctx := context.Background()
	before := fs.Stats().BytesRead
	var calls int
	count := func(wal.Record) error {
		calls++
		return nil
	}
	require.NoError(t, w.ReplayShardRange(32, 1, 6, count))
	require.Equal(t, 6, calls)
	span := fs.Stats().BytesRead - before
	require.Greater(t, span, int64(8192))

	calls = 0
	before = fs.Stats().BytesRead
	for _, limits := range []wal.ReplayLimits{{MaxSegments: 1}, {MaxBytes: span - 1}} {
		require.ErrorIs(t, w.ReplayShardRangeContext(ctx, 32, 1, 6, limits, count), wal.ErrReplayLimit)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, w.ReplayShardRangeContext(canceled, 32, 1, 6, wal.ReplayLimits{}, count), context.Canceled)
	require.Equal(t, before, fs.Stats().BytesRead)
	require.Zero(t, calls)

	limits := wal.ReplayLimits{MaxSegments: 2, MaxBytes: span}
	require.NoError(t, w.ReplayShardRangeContext(ctx, 32, 1, 6, limits, count))
	require.Equal(t, 6, calls)

	calls = 0
	before = fs.Stats().BytesRead
	midBatch, cancel := context.WithCancel(ctx)
	defer cancel()
	err = w.ReplayShardRangeContext(midBatch, 32, 1, 6, limits, func(wal.Record) error {
		calls++
		cancel()
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, calls)
	require.Less(t, fs.Stats().BytesRead-before, int64(4096))
	reclaimed, err := w.Reclaim(func(uint32) uint64 { return 100 }, 0)
	require.NoError(t, err)
	require.Equal(t, 3, reclaimed)
}

func TestReplayShardRangeLastBatchBytes(t *testing.T) {
	for _, last := range []wal.RecordType{wal.RecKVOp, wal.RecShardReset, wal.RecShardTruncate} {
		t.Run(last.String(), func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(33))
			open := func() *wal.WAL {
				t.Helper()
				w, err := wal.Open(fs, wal.WithPerShardLSN(true), wal.WithLZ4(true))
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, w.Close()) })
				return w
			}
			w := open()
			rec := wal.Record{ShardID: 32, Type: wal.RecKVOp, Term: 1, Payload: make([]byte, 4096)}
			_, err := w.Append(rec)
			require.NoError(t, err)
			st, ok := w.ShardState(32)
			require.True(t, ok)
			var start int64
			wantRecords := 1
			switch last {
			case wal.RecShardReset:
				start = w.Stats().DiskBytesWritten
				require.NoError(t, w.AppendShardReset(32, 2, 1, st.PrefixHash))
				wantRecords = 0
			case wal.RecShardTruncate:
				_, err = w.Append(rec)
				require.NoError(t, err)
				require.NoError(t, w.AppendShardTruncate(32, 1, 1, st.PrefixHash))
			}
			span := w.Stats().DiskBytesWritten - start
			rec.ShardID = 1
			_, err = w.Append(rec)
			require.NoError(t, err)
			all := w.Stats().DiskBytesWritten - start

			check := func(limit int64) {
				t.Helper()
				before := fs.Stats().BytesRead
				var calls int
				visit := func(wal.Record) error {
					calls++
					return nil
				}
				limits := wal.ReplayLimits{MaxBytes: limit - 1}
				require.ErrorIs(t, w.ReplayShardRangeContext(t.Context(), 32, 1, 0, limits, visit), wal.ErrReplayLimit)
				require.Equal(t, before, fs.Stats().BytesRead)
				require.Zero(t, calls)
				limits.MaxBytes = limit
				require.NoError(t, w.ReplayShardRangeContext(t.Context(), 32, 1, 0, limits, visit))
				require.Equal(t, wantRecords, calls)
				require.Equal(t, span, fs.Stats().BytesRead-before)
			}

			check(span)
			require.NoError(t, w.Close())
			w = open()
			check(span)
			require.NoError(t, w.SealActiveSegment())
			check(span)
			require.NoError(t, w.Close())
			w = open()
			// a reset or truncate forces recovery to read the batch headers
			// again.  the footer alone cannot exclude trailing batches.
			if last == wal.RecKVOp {
				check(all)
			} else {
				check(span)
			}
		})
	}
}

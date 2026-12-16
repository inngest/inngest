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

func TestReplayShardRangeCountsTrailingBatches(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(33))
	w, err := wal.Open(fs, wal.WithPerShardLSN(true), wal.WithLZ4(false))
	require.NoError(t, err)
	defer w.Close()

	_, err = w.Append(wal.Record{ShardID: 32, Type: wal.RecKVOp, Term: 1})
	require.NoError(t, err)
	limits := wal.ReplayLimits{MaxBytes: 1024}
	ctx := context.Background()
	visit := func(wal.Record) error { return nil }
	require.NoError(t, w.ReplayShardRangeContext(ctx, 32, 1, 1, limits, visit))
	_, err = w.Append(wal.Record{ShardID: 1, Type: wal.RecKVOp, Term: 1, Payload: make([]byte, 2048)})
	require.NoError(t, err)
	before := fs.Stats().BytesRead
	require.ErrorIs(t, w.ReplayShardRangeContext(ctx, 32, 1, 1, limits, visit), wal.ErrReplayLimit)
	require.Equal(t, before, fs.Stats().BytesRead)
}

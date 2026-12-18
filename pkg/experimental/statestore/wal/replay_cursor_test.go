package wal_test

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestShardReplayCursorSingleScan(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(72))
	w, err := wal.Open(fs, wal.WithPerShardLSN(true), wal.WithLZ4(true))
	require.NoError(t, err)
	defer w.Close()

	rec := wal.Record{ShardID: 1, Type: wal.RecKVOp, Term: 1, Payload: bytes.Repeat([]byte{5}, 4096)}
	other := wal.Record{ShardID: 2, Type: wal.RecKVOp, Term: 1}
	batch := []wal.Record{rec, other, rec}
	_, err = w.AppendBatch(batch)
	require.NoError(t, err)
	first := w.Stats().DiskBytesWritten
	require.NoError(t, w.SealActiveSegment())
	_, err = w.Append(other)
	require.NoError(t, err)
	require.NoError(t, w.SealActiveSegment())
	before := w.Stats().DiskBytesWritten
	_, err = w.AppendBatch(batch)
	require.NoError(t, err)
	total := first + w.Stats().DiskBytesWritten - before

	reads := fs.Stats().BytesRead
	for _, limits := range []wal.ReplayLimits{{MaxSegments: 1}, {MaxBytes: total - 1}} {
		cursor, err := w.NewShardReplayCursor(1, 1, 0, limits)
		require.ErrorIs(t, err, wal.ErrReplayLimit)
		require.Nil(t, cursor)
	}
	cursor, err := w.NewShardReplayCursor(1, 1, 0, wal.ReplayLimits{MaxSegments: 2, MaxBytes: total})
	require.NoError(t, err)
	defer cursor.Close()
	require.Equal(t, reads, fs.Stats().BytesRead)
	require.Zero(t, cursor.BytesScanned())

	// the cursor must keep the original end offset and file handle when
	// the writer appends another batch and seals the active segment.
	_, err = w.Append(rec)
	require.NoError(t, err)
	require.NoError(t, w.SealActiveSegment())
	safe := func(uint32) uint64 { return 100 }
	for i, wantBytes := range []int64{first, first, total, total} {
		ctx, cancel := context.WithCancel(t.Context())
		got, err := cursor.Next(ctx)
		cancel()
		require.NoError(t, err)
		require.Equal(t, uint64(i+1), got.LSN)
		require.Equal(t, rec.ShardID, got.ShardID)
		require.Equal(t, rec.Payload, got.Payload)
		require.Equal(t, wantBytes, fs.Stats().BytesRead-reads)
		require.Equal(t, uint64(wantBytes), cursor.BytesScanned())
		if i == 1 {
			n, err := w.Reclaim(safe, 0)
			require.NoError(t, err)
			require.Equal(t, 2, n)
		}
	}
	_, err = cursor.Next(t.Context())
	require.ErrorIs(t, err, io.EOF)
	cursor.Close()
	require.Equal(t, uint64(total), cursor.BytesScanned())
	n, err := w.Reclaim(safe, 0)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, 1, fs.Stats().OpenHandles)
}

func TestShardReplayCursorPauseBeforeBatch(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(75))
	w, err := wal.Open(fs, wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer w.Close()
	rec := wal.Record{ShardID: 1, Type: wal.RecKVOp, Term: 1}
	other := wal.Record{ShardID: 2, Type: wal.RecKVOp, Term: 1}
	write := func(recs ...wal.Record) int64 {
		t.Helper()
		before := w.Stats().DiskBytesWritten
		_, err := w.AppendBatch(recs)
		require.NoError(t, err)
		return w.Stats().DiskBytesWritten - before
	}
	// the first two batches have an LSN below the range.  the third
	// has an LSN in range but belongs to the other shard.
	write(rec)
	write(other)
	third := write(other)
	fourth := write(rec, rec, other)
	require.NoError(t, w.SealActiveSegment())
	fifth := write(rec)
	require.NoError(t, w.SealActiveSegment())

	cursor, err := w.NewShardReplayCursor(1, 2, 4, wal.ReplayLimits{})
	require.NoError(t, err)
	defer cursor.Close()
	start := fs.Stats().BytesRead
	paused := func(maxBytes uint64, want int64) {
		t.Helper()
		_, err := cursor.NextWithin(t.Context(), func() bool { return cursor.BytesScanned() >= maxBytes })
		require.ErrorIs(t, err, wal.ErrReplayPaused)
		require.Equal(t, want, fs.Stats().BytesRead-start)
		require.Equal(t, uint64(want), cursor.BytesScanned())
	}
	paused(0, 0)
	require.Equal(t, 1, fs.Stats().OpenHandles)
	paused(1, wal.BatchHeaderSize)
	paused(cursor.BytesScanned()+1, 2*wal.BatchHeaderSize)
	total := 2*wal.BatchHeaderSize + third
	paused(cursor.BytesScanned()+1, total)
	paused(cursor.BytesScanned(), total)

	limit := cursor.BytesScanned() + 1
	total += fourth
	for _, lsn := range []uint64{2, 3} {
		got, err := cursor.NextWithin(t.Context(), func() bool { return cursor.BytesScanned() >= limit })
		require.NoError(t, err)
		require.Equal(t, lsn, got.LSN)
		require.Equal(t, total, fs.Stats().BytesRead-start)
	}
	paused(limit, total)
	require.Equal(t, 1, fs.Stats().OpenHandles)
	n, err := w.Reclaim(func(uint32) uint64 { return 100 }, 0)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	got, err := cursor.Next(t.Context())
	require.NoError(t, err)
	require.Equal(t, uint64(4), got.LSN)
	require.Equal(t, total+fifth, fs.Stats().BytesRead-start)
	_, err = cursor.NextWithin(t.Context(), func() bool { return true })
	require.ErrorIs(t, err, io.EOF)
}

func TestShardReplayCursorRelease(t *testing.T) {
	for _, how := range []string{"unread", "mid_batch", "paused", "paused_canceled", "canceled", "during_header", "read_error"} {
		t.Run(how, func(t *testing.T) {
			fs := sim.NewSimFS(sim.NewRand(73))
			clock := sim.NewSimClock(time.Unix(1, 0))
			fs.SetClock(clock)
			w, err := wal.Open(fs, wal.WithPerShardLSN(true), wal.WithClock(clock))
			require.NoError(t, err)
			defer w.Close()
			rec := wal.Record{ShardID: 1, Type: wal.RecKVOp, Term: 1}
			for range 2 {
				_, err := w.AppendBatch([]wal.Record{rec, rec})
				require.NoError(t, err)
				require.NoError(t, w.SealActiveSegment())
			}
			cursor, err := w.NewShardReplayCursor(1, 1, 4, wal.ReplayLimits{})
			require.NoError(t, err)
			defer cursor.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			before := fs.Stats().BytesRead
			switch how {
			case "unread":
				cursor.Close()
			case "paused", "paused_canceled":
				stop := func() bool { return true }
				_, err = cursor.NextWithin(ctx, stop)
				require.ErrorIs(t, err, wal.ErrReplayPaused)
				if how == "paused_canceled" {
					cancel()
					_, err = cursor.NextWithin(ctx, stop)
					require.ErrorIs(t, err, context.Canceled)
				} else {
					cursor.Close()
				}
			case "mid_batch", "canceled":
				_, err = cursor.Next(ctx)
				require.NoError(t, err)
				if how == "canceled" {
					cancel()
					_, err = cursor.Next(ctx)
					require.ErrorIs(t, err, context.Canceled)
				} else {
					cursor.Close()
				}
			case "during_header":
				fs.InjectLatencySpike(time.Millisecond, 1)
				clock.AfterFunc(time.Millisecond, cancel)
				_, err = cursor.Next(ctx)
				require.ErrorIs(t, err, context.Canceled)
				require.Equal(t, int64(wal.BatchHeaderSize), fs.Stats().BytesRead-before)
			case "read_error":
				fs.InjectReadError(sim.ErrInjectedIO, 1)
				_, err = cursor.Next(ctx)
				require.ErrorIs(t, err, sim.ErrInjectedIO)
			}
			_, err = cursor.Next(t.Context())
			require.ErrorIs(t, err, io.EOF)
			cursor.Close()
			require.Equal(t, uint64(fs.Stats().BytesRead-before), cursor.BytesScanned())
			n, err := w.Reclaim(func(uint32) uint64 { return 100 }, 0)
			require.NoError(t, err)
			require.Equal(t, 2, n)
			require.Equal(t, 1, fs.Stats().OpenHandles)
		})
	}
}

func TestShardReplayCursorResetAndTruncate(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(74))
	w, err := wal.Open(fs, wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer w.Close()
	rec := wal.Record{ShardID: 1, Type: wal.RecKVOp, Term: 1}
	_, err = w.Append(rec)
	require.NoError(t, err)
	require.NoError(t, w.AppendShardReset(1, 2, 8, 81))
	rec.Term = 2
	_, err = w.AppendBatch([]wal.Record{rec, rec})
	require.NoError(t, err)
	anchor, ok := w.ShardState(1)
	require.True(t, ok)
	_, err = w.Append(rec)
	require.NoError(t, err)
	require.NoError(t, w.SealActiveSegment())
	require.NoError(t, w.AppendShardTruncate(1, 2, 10, anchor.PrefixHash))
	rec.Term = 3
	_, err = w.AppendBatch([]wal.Record{rec, rec})
	require.NoError(t, err)

	before := fs.Stats().BytesRead
	cursor, err := w.NewShardReplayCursor(1, 10, 11, wal.ReplayLimits{})
	require.NoError(t, err)
	defer cursor.Close()
	for _, want := range []wal.Record{{LSN: 10, Term: 2}, {LSN: 11, Term: 3}} {
		got, err := cursor.Next(t.Context())
		require.NoError(t, err)
		require.Equal(t, want.LSN, got.LSN)
		require.Equal(t, want.Term, got.Term)
		require.Equal(t, uint64(fs.Stats().BytesRead-before), cursor.BytesScanned())
	}
	_, err = cursor.Next(t.Context())
	require.ErrorIs(t, err, io.EOF)
}

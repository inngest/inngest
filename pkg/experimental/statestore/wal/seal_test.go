package wal_test

import (
	"errors"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestSealTrimsSegmentBeforeSync(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(42))
	var ops []string
	var written, trimmed int64
	hooks := &hookFileStore{
		FileStore: fs,
		onPwrite: func(name string, off int64, n int) error {
			if name == "wal-00000001.seg" {
				written = off + int64(n)
				ops = append(ops, "write")
			}
			return nil
		},
		onTruncate: func(name string, size int64) error {
			require.Equal(t, "wal-00000001.seg", name)
			trimmed = size
			ops = append(ops, "truncate")
			return nil
		},
		onFdatasync: func() error {
			ops = append(ops, "sync")
			return nil
		},
	}
	w, err := wal.Open(hooks)
	require.NoError(t, err)
	defer w.Close()
	_, err = w.AppendSync(wal.Record{Type: wal.RecKVOp, ShardID: 1, Term: 1})
	require.NoError(t, err)
	ops = nil
	require.NoError(t, w.SealActiveSegment())
	require.GreaterOrEqual(t, len(ops), 3)
	require.Equal(t, []string{"write", "truncate", "sync"}, ops[:3])
	require.Equal(t, written, trimmed)
	require.Equal(t, written, int64(len(fs.DurableSnapshot()["wal-00000001.seg"])))
}

func TestSealTruncateFailurePreservesSyncedRecord(t *testing.T) {
	fs := sim.NewSimFS(sim.NewRand(43))
	fault := errors.New("truncate failed")
	w, err := wal.Open(&hookFileStore{
		FileStore:  fs,
		onTruncate: func(string, int64) error { return fault },
	}, wal.WithSegmentBytes(1))
	require.NoError(t, err)
	rec := wal.Record{Type: wal.RecKVOp, ShardID: 1, Term: 1, Payload: []byte("value")}
	// the first append forces rotation after sync.  returning an error for
	// that append would let the caller retry a record already on disk.
	lsn, err := w.AppendSync(rec)
	require.NoError(t, err)
	require.Equal(t, uint64(1), lsn)
	require.True(t, w.Halted())
	_, err = w.AppendSync(rec)
	require.ErrorIs(t, err, fault)
	require.ErrorIs(t, err, wal.ErrWALHalted)
	fs.Crash(sim.PowerLossDropAll)
	_ = w.Close()

	recovered, err := wal.Open(fs)
	require.NoError(t, err)
	defer recovered.Close()
	var values []string
	require.NoError(t, recovered.Replay(0, func(r wal.Record) error {
		values = append(values, string(r.Payload))
		return nil
	}))
	require.Equal(t, []string{"value"}, values)
}

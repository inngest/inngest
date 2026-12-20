package wal_test

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func admissionStripes(t *testing.T) (*wal.NodeWALCoordinator, *wal.NodeWALCoordinator) {
	t.Helper()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coords := make([]*wal.NodeWALCoordinator, 2)
	for i := range coords {
		fs := sim.NewSimFS(sim.NewRand(uint64(i + 1)))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithWALDelay(time.Second), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, w.Close()) })
		coords[i] = wal.NewNodeWALCoordinator(w, clk)
	}
	a, b := coords[0], coords[1]
	wal.ShareNodeAdmission(coords)
	clear(coords)
	return a, b
}

func TestShareNodeAdmissionPending(t *testing.T) {
	a, b := admissionStripes(t)
	for i, c := range []*wal.NodeWALCoordinator{a, b} {
		_, err := c.WAL().Append(wal.Record{Type: wal.RecSaveStep, ShardID: uint32(i + 1), Term: 1, Payload: make([]byte, 256*(1+i))})
		require.NoError(t, err)
	}
	localA, localB := a.WAL().PendingBytes(), b.WAL().PendingBytes()
	require.Positive(t, localA)
	require.Greater(t, localB, localA)
	a.SetMaxWALPendingBytes(localA + localB)
	for _, c := range []*wal.NodeWALCoordinator{a, b} {
		require.Equal(t, localA+localB, c.WALPendingBytes())
		require.Equal(t, c.MaxWALPendingBytes(), c.WALPendingBytes())
		require.Less(t, c.WAL().PendingBytes(), c.MaxWALPendingBytes())
	}
	var pending int64
	require.Zero(t, testing.AllocsPerRun(100, func() { pending = b.WALPendingBytes() }))
	require.Equal(t, localA+localB, pending)
	require.NoError(t, a.WAL().Flush())
	require.Equal(t, localB, a.WALPendingBytes())
	require.Equal(t, localB, b.WALPendingBytes())
	require.Zero(t, a.WAL().PendingBytes())
	b.SetMaxWALPendingBytes(-1)
	require.Zero(t, a.MaxWALPendingBytes())
	b.SetDrainRate(1234)
	require.Same(t, a.DrainLimiter(), b.DrainLimiter())
	require.Equal(t, int64(1234), a.DrainLimiter().Rate())

	// checkpoint and replica state still belong to the WAL that holds the shard.
	a.RegisterShard(1)
	a.SetShardAutoSync(1, true)
	_, onA := a.EffectiveSafeLSN(1)
	_, onB := b.EffectiveSafeLSN(1)
	require.True(t, onA)
	require.False(t, onB)
	require.False(t, b.IsAutoSync(1))
}

func TestShareNodeAdmissionDisk(t *testing.T) {
	a, b := admissionStripes(t)
	a.SetDiskSpaceLimits(0, 80, 70)
	require.True(t, b.UpdateDiskSpace(190, 1000))
	require.True(t, a.DiskFull())
	require.True(t, a.UpdateDiskSpace(250, 1000))
	require.True(t, b.UpdateDataDiskSpace(180, 1000))
	require.True(t, a.UpdateDiskSpace(400, 1000))
	free, total, full := b.DiskSpaceSnapshot()
	require.Equal(t, uint64(180), free)
	require.Equal(t, uint64(1000), total)
	require.True(t, full)
	require.False(t, a.UpdateDataDiskSpace(310, 1000))
	require.False(t, b.DiskFull())
	wv, dv := b.DiskSpaceByVolume()
	require.Equal(t, uint64(400), wv.FreeBytes)
	require.Equal(t, uint64(310), dv.FreeBytes)
}

func TestShareNodeAdmissionConcurrent(t *testing.T) {
	a, b := admissionStripes(t)
	var wg sync.WaitGroup
	for i, c := range []*wal.NodeWALCoordinator{a, b} {
		wg.Go(func() {
			for j := range 100 {
				c.UpdateDiskSpace(uint64(100+j), 1000)
				c.UpdateDataDiskSpace(uint64(200-j), 1000)
				c.SetMaxWALPendingBytes(int64(j))
				_, err := c.WAL().Append(wal.Record{Type: wal.RecSaveStep, ShardID: uint32(i + 1), Term: 1, Payload: []byte{1}})
				if err != nil {
					t.Error(err)
					return
				}
				_ = c.WALPendingBytes()
				_ = c.DiskFull()
				_ = c.MaxWALPendingBytes()
			}
		})
	}
	wg.Wait()
	require.Equal(t, a.WALPendingBytes(), b.WALPendingBytes())
	require.Equal(t, a.DiskFull(), b.DiskFull())
	require.Equal(t, a.MaxWALPendingBytes(), b.MaxWALPendingBytes())
}

func TestWALPendingBytesWithoutWAL(t *testing.T) {
	var c wal.NodeWALCoordinator
	require.Zero(t, c.WALPendingBytes())
	require.Zero(t, wal.NewNodeWALCoordinator(nil, nil).WALPendingBytes())
}

func TestStripeAdmissionDuringFlush(t *testing.T) {
	t.Run("success", func(t *testing.T) { testStripeAdmissionDuringFlush(t, false) })
	t.Run("checkpoint halt", func(t *testing.T) { testStripeAdmissionDuringFlush(t, true) })
}

func testStripeAdmissionDuringFlush(t *testing.T, halt bool) {
	var stall atomic.Bool
	entered, resume := make(chan struct{}), make(chan struct{})
	storage := sim.NewSimFS(sim.NewRand(992))
	fs := &hookFileStore{FileStore: storage, onFdatasync: func() error {
		if stall.CompareAndSwap(true, false) {
			close(entered)
			<-resume
		}
		return nil
	}}
	logs, layout, err := wal.OpenStripes(fs, 2, wal.WithPerShardLSN(true), wal.WithWALDelay(time.Hour))
	require.NoError(t, err)
	defer layout.Close()
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	require.NoError(t, layout.Bind(1))
	a, b := wal.NewNodeWALCoordinator(logs[0], nil), wal.NewNodeWALCoordinator(logs[1], nil)
	wal.ShareNodeAdmission([]*wal.NodeWALCoordinator{a, b})
	rec := wal.Record{Type: wal.RecSaveStep, ShardID: 1, Term: 1, Payload: []byte("batch")}
	_, err = logs[0].Append(rec)
	require.NoError(t, err)
	want := a.WALPendingBytes()
	require.Positive(t, want)
	stall.Store(true)
	done := make(chan error, 1)
	go func() { done <- logs[0].Flush() }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no sync")
	}
	require.Equal(t, want, b.WALPendingBytes())
	_, err = logs[0].Append(rec)
	require.NoError(t, err)
	require.Equal(t, 2*want, b.WALPendingBytes())
	require.Equal(t, int(2*want), logs[0].Stats().PendingBytes)
	if halt {
		storage.InjectWriteError(sim.ErrInjectedIO, 1)
		require.ErrorIs(t, logs[0].SetCheckpoint(1, 1), wal.ErrWALHalted)
		require.Equal(t, want, b.WALPendingBytes())
		require.Equal(t, int(want), logs[0].Stats().PendingBytes)
		release()
		<-done
		require.Zero(t, b.WALPendingBytes())
		require.ErrorIs(t, layout.Close(), wal.ErrWALHalted)
		return
	}
	release()
	require.NoError(t, <-done)
	require.NoError(t, logs[0].Flush())
	require.Zero(t, b.WALPendingBytes())
}

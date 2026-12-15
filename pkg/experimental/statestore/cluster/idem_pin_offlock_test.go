package cluster

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// ckptReadBlockFS stops the first read open of a file in a "<db>.ckpt-<id>"
// pin directory until release is closed.  only the CRC32C pass of the pin
// opens those files for reading.
type ckptReadBlockFS struct {
	vfs.FS
	armed   atomic.Bool
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (f *ckptReadBlockFS) Open(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	if f.armed.Load() && strings.Contains(name, ".ckpt-") {
		f.once.Do(func() {
			close(f.entered)
			<-f.release
		})
	}
	return f.FS.Open(name, opts...)
}

// the idem Pebble pin computes the CRC32C of each checkpoint file after it
// releases the Pebble write lock and the reclaim lock.  if the CRC pass runs
// under those locks, claims and WAL reclaim stop for the full read of the
// checkpoint, which grows with the DB size.
func TestIdemPebblePinChecksumRunsOffLock(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	fs := &ckptReadBlockFS{
		FS:      vfs.Default,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	var releaseOnce sync.Once
	releaseFS := func() { releaseOnce.Do(func() { close(fs.release) }) }
	defer releaseFS()

	w, err := wal.Open(sim.NewSimFS(sim.NewRand(11)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:    idemTestShard,
		Clock:      clk,
		WALCoord:   coord,
		DefaultTTL: 24 * time.Hour,
		PebbleDir:  filepath.Join(t.TempDir(), "idem-pebble"),
		PebbleFS:   fs,
	})
	require.NoError(t, err)
	defer func() {
		releaseFS()
		_ = s.Close()
		_ = coord.Close()
	}()

	for i := range 50 {
		_, st, err := s.Claim(ctx, "acct", fmt.Sprintf("k-%04d", i), idemTestRun(i+1), 24*time.Hour)
		require.NoError(t, err)
		require.Equal(t, IdemClaimCreated, st)
	}
	require.NoError(t, s.ReclaimWAL())

	type pinResult struct {
		unpin func()
		err   error
	}
	fs.armed.Store(true)
	pinDone := make(chan pinResult, 1)
	go func() {
		_, _, _, unpin, err := s.FileSnapshotStore().PinSnapshotWithHandle(0)
		pinDone <- pinResult{
			unpin: unpin,
			err:   err,
		}
	}()
	select {
	case <-fs.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the pin did not open a checkpoint file")
	}

	opsDone := make(chan error, 1)
	go func() {
		for i := 50; i < 60; i++ {
			if _, _, err := s.Claim(ctx, "acct", fmt.Sprintf("k-%04d", i), idemTestRun(i+1), 24*time.Hour); err != nil {
				opsDone <- err
				return
			}
		}
		opsDone <- s.ReclaimWAL()
	}()
	select {
	case err := <-opsDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		releaseFS()
		t.Fatal("claims and WAL reclaim waited for the checkpoint CRC pass")
	}

	releaseFS()
	res := <-pinDone
	require.NoError(t, res.err)
	res.unpin()
}

package cluster

import (
	"errors"
	"hash/crc32"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

var (
	errIdemTmpRemove  = errors.New("test: remove idem.snap.tmp failed")
	errIdemTmpSyncDir = errors.New("test: sync snapshot dir failed")
)

// idemTmpCleanupFailFS fails the remove of idem.snap.tmp and every directory
// sync while armed is set.
type idemTmpCleanupFailFS struct {
	sys.FileStore
	armed atomic.Bool
}

func (f *idemTmpCleanupFailFS) Remove(name string) error {
	if f.armed.Load() && name == idemSnapTmpFilename {
		return errIdemTmpRemove
	}
	return f.FileStore.Remove(name)
}

func (f *idemTmpCleanupFailFS) SyncDir() error {
	if f.armed.Load() {
		return errIdemTmpSyncDir
	}
	return f.FileStore.SyncDir()
}

// a rejected idem.snap chunk set must report a failed remove or directory
// sync of idem.snap.tmp next to the rejection.  if these errors are dropped,
// the caller retries as if the rejected file is gone.
func TestIdemMemSnapFinalizeRejectSurfacesCleanupErrors(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_768_750_000, 0))
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(4801)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()
	snapFS := &idemTmpCleanupFailFS{FileStore: sim.NewSimFS(sim.NewRand(4802))}
	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:    idemTestShard,
		Clock:      clk,
		WALCoord:   coord,
		SnapFS:     snapFS,
		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	fss := s.FileSnapshotStore()
	require.NoError(t, fss.WipeForInstall())
	blob := encodeIdemDiskSnapshot(1, 0, 0, nil)

	t.Run("checksum_mismatch", func(t *testing.T) {
		require.NoError(t, fss.WriteSnapshotChunk(SnapshotFamilyBlock, idemSnapFilename, 0, blob))
		snapFS.armed.Store(true)
		err := fss.FinalizeSnapshotFile(SnapshotFamilyBlock, idemSnapFilename, 0xDEADBEEF)
		snapFS.armed.Store(false)
		require.ErrorIs(t, err, ErrInvalidMessage)
		require.ErrorIs(t, err, errIdemTmpRemove)
		require.ErrorIs(t, err, errIdemTmpSyncDir)
	})

	t.Run("decode_failure", func(t *testing.T) {
		bad := []byte("not an idem snapshot")
		require.NoError(t, fss.WriteSnapshotChunk(SnapshotFamilyBlock, idemSnapFilename, 0, bad))
		snapFS.armed.Store(true)
		err := fss.FinalizeSnapshotFile(SnapshotFamilyBlock, idemSnapFilename, crc32.Checksum(bad, idemSnapCRC32Table))
		snapFS.armed.Store(false)
		require.Error(t, err)
		require.ErrorIs(t, err, errIdemTmpRemove)
		require.ErrorIs(t, err, errIdemTmpSyncDir)
	})
}

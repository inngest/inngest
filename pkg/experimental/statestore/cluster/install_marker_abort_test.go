package cluster

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// markerFaultFileStore wraps *sim.SimFS to simulate RemoveInstallMarker
// unlinking install.inprogress and then failing SyncDir with EIO, and
// optionally failing subsequent install.inprogress re-writes.
type markerFaultFileStore struct {
	*sim.SimFS

	mu                     sync.Mutex
	armOnMarkerRemove      bool
	failSyncDirAfterRemove int
	failAllSyncDir         bool
	failNextMarkerWrites   int
	failAllMarkerWrites    bool
	markerUnlinked         bool
}

func (f *markerFaultFileStore) arm(failNextWrites int, failAll bool) {
	f.mu.Lock()
	f.armOnMarkerRemove = true
	f.failSyncDirAfterRemove = 0
	f.failAllSyncDir = false
	f.failNextMarkerWrites = failNextWrites
	f.failAllMarkerWrites = failAll
	f.markerUnlinked = false
	f.mu.Unlock()
}

func (f *markerFaultFileStore) clear() {
	f.mu.Lock()
	f.armOnMarkerRemove = false
	f.failSyncDirAfterRemove = 0
	f.failAllSyncDir = false
	f.failNextMarkerWrites = 0
	f.failAllMarkerWrites = false
	f.mu.Unlock()
}

func (f *markerFaultFileStore) Remove(name string) error {
	err := f.SimFS.Remove(name)
	if err == nil && name == installmarker.FileName {
		f.mu.Lock()
		if f.armOnMarkerRemove {
			f.markerUnlinked = true
			// Fail only the SyncDir inside RemoveInstallMarker; leave unrelated
			// WipeLocal SyncDir calls working so a buggy AbortSnapshotInstall
			// actually succeeds in deleting snapshot data!
			f.failSyncDirAfterRemove = 1
			f.armOnMarkerRemove = false
		}
		f.mu.Unlock()
	}
	return err
}

func (f *markerFaultFileStore) Open(name string) (sys.File, error) {
	if name == installmarker.FileName {
		f.mu.Lock()
		if f.markerUnlinked {
			if f.failAllMarkerWrites {
				f.mu.Unlock()
				return nil, syscall.EIO
			}
			if f.failNextMarkerWrites > 0 {
				f.failNextMarkerWrites--
				f.mu.Unlock()
				return nil, syscall.EIO
			}
		}
		f.mu.Unlock()
	}
	return f.SimFS.Open(name)
}

func (f *markerFaultFileStore) SyncDir() error {
	f.mu.Lock()
	if f.failAllSyncDir {
		f.mu.Unlock()
		return syscall.EIO
	}
	if f.failSyncDirAfterRemove > 0 {
		f.failSyncDirAfterRemove--
		f.mu.Unlock()
		return syscall.EIO
	}
	f.mu.Unlock()
	return f.SimFS.SyncDir()
}

// markerFaultVFS wraps a Pebble vfs.FS to simulate RemoveInstallMarker
// unlinking .marker/install.inprogress and then failing OpenDir(.marker).Sync()
// with EIO, plus optional failures on subsequent marker re-writes.
type markerFaultVFS struct {
	vfs.FS

	mu                   sync.Mutex
	armOnMarkerRemove    bool
	failSyncDirAfterRm   int
	failAllMarkerSync    bool
	failNextMarkerWrites int
	failAllMarkerWrites  bool
	markerUnlinked       bool
}

func (f *markerFaultVFS) arm(failNextWrites int, failAll bool) {
	f.mu.Lock()
	f.armOnMarkerRemove = true
	f.failSyncDirAfterRm = 0
	f.failAllMarkerSync = false
	f.failNextMarkerWrites = failNextWrites
	f.failAllMarkerWrites = failAll
	f.markerUnlinked = false
	f.mu.Unlock()
}

func (f *markerFaultVFS) clear() {
	f.mu.Lock()
	f.armOnMarkerRemove = false
	f.failSyncDirAfterRm = 0
	f.failAllMarkerSync = false
	f.failNextMarkerWrites = 0
	f.failAllMarkerWrites = false
	f.mu.Unlock()
}

func (f *markerFaultVFS) isMarkerFile(name string) bool {
	return strings.HasSuffix(name, "/"+installmarker.FileName) || name == installmarker.FileName
}

func (f *markerFaultVFS) isMarkerDir(name string) bool {
	return strings.HasSuffix(name, ".marker")
}

func (f *markerFaultVFS) Remove(name string) error {
	err := f.FS.Remove(name)
	if err == nil && f.isMarkerFile(name) {
		f.mu.Lock()
		if f.armOnMarkerRemove {
			f.markerUnlinked = true
			f.failSyncDirAfterRm = 1
			f.armOnMarkerRemove = false
		}
		f.mu.Unlock()
	}
	return err
}

func (f *markerFaultVFS) Create(name string, cat vfs.DiskWriteCategory) (vfs.File, error) {
	if f.isMarkerFile(name) {
		f.mu.Lock()
		if f.markerUnlinked {
			if f.failAllMarkerWrites {
				f.mu.Unlock()
				return nil, syscall.EIO
			}
			if f.failNextMarkerWrites > 0 {
				f.failNextMarkerWrites--
				f.mu.Unlock()
				return nil, syscall.EIO
			}
		}
		f.mu.Unlock()
	}
	return f.FS.Create(name, cat)
}

func (f *markerFaultVFS) OpenReadWrite(name string, cat vfs.DiskWriteCategory, opts ...vfs.OpenOption) (vfs.File, error) {
	if f.isMarkerFile(name) {
		f.mu.Lock()
		if f.markerUnlinked {
			if f.failAllMarkerWrites {
				f.mu.Unlock()
				return nil, syscall.EIO
			}
			if f.failNextMarkerWrites > 0 {
				f.failNextMarkerWrites--
				f.mu.Unlock()
				return nil, syscall.EIO
			}
		}
		f.mu.Unlock()
	}
	return f.FS.OpenReadWrite(name, cat, opts...)
}

func (f *markerFaultVFS) OpenDir(name string) (vfs.File, error) {
	d, err := f.FS.OpenDir(name)
	if err != nil {
		return nil, err
	}
	if !f.isMarkerDir(name) {
		return d, nil
	}
	return &markerFaultVFSDir{File: d, parent: f}, nil
}

type markerFaultVFSDir struct {
	vfs.File
	parent *markerFaultVFS
}

func (d *markerFaultVFSDir) Sync() error {
	d.parent.mu.Lock()
	if d.parent.failAllMarkerSync {
		d.parent.mu.Unlock()
		return syscall.EIO
	}
	if d.parent.failSyncDirAfterRm > 0 {
		d.parent.failSyncDirAfterRm--
		d.parent.mu.Unlock()
		return syscall.EIO
	}
	d.parent.mu.Unlock()
	return d.File.Sync()
}

// transferAllSnapshotFiles streams every pinned file from src to dst and
// finalizes each file with its CRC32C checksum (without calling ResetFromSnapshot).
func transferAllSnapshotFiles(t *testing.T, src, dst FileSnapshotStore, minSnapLSN uint64) uint64 {
	t.Helper()
	pinID, actualLSN, files, unpin, err := src.PinSnapshotWithHandle(minSnapLSN)
	require.NoError(t, err)
	defer unpin()
	require.NotEmpty(t, files)

	require.NoError(t, dst.WipeForInstall())
	buf := make([]byte, 32<<10)
	for _, sf := range files {
		var off int64
		for {
			n, rErr := src.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
			if n > 0 {
				require.NoError(t, dst.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]))
				off += int64(n)
			}
			if errors.Is(rErr, io.EOF) {
				break
			}
			require.NoError(t, rErr)
			if n == 0 {
				break
			}
		}
		require.NoError(t, dst.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
	}
	return actualLSN
}

// TestInstallMarkerAbortAllEngines verifies the marker invariant across ALL FOUR
// engines (KV Mem+FS, KV Pebble, Idem Mem+SnapFS, Idem Pebble, Queue Cold, Run Cold):
//
// When RemoveInstallMarker fails AFTER unlinking install.inprogress (e.g. SyncDir
// returns EIO) while WAL already contains RecShardReset(snapLSN), and the caller
// subsequently invokes AbortSnapshotInstall:
//   - Case 1 (rewrite succeeds during AbortSnapshotInstall): install.inprogress is
//     durably restored BEFORE wiping snapshot data -> reopen latches NeedsCatchup=true.
//   - Case 2 (rewrite fails during AbortSnapshotInstall): AbortSnapshotInstall MUST
//     refuse to delete snapshot data -> on reopen after disk recovery, either
//     NeedsCatchup==true OR the full snapshot data at snapLSN is intact and readable.
//
// In NO case may a shard reopen empty at snapLSN with NeedsCatchup==false.
func TestInstallMarkerAbortAllEngines(t *testing.T) {
	ctx := context.Background()
	modes := []struct {
		name           string
		failNextWrites int
		failAllWrites  bool
	}{
		{
			name:           "marker_rewritten_then_abort_needs_catchup",
			failNextWrites: 1, // fail rewrite inside ResetFromSnapshot so AbortSnapshotInstall must restore it
			failAllWrites:  false,
		},
		{
			name:           "marker_rewrite_fails_abort_preserves_snapshot",
			failNextWrites: 0,
			failAllWrites:  true, // fail all marker rewrites so AbortSnapshotInstall must preserve snapshot data
		},
	}

	// 1. KV (MemKVSnapshotter with metaFS)
	t.Run("KV_MemFS", func(t *testing.T) {
		for _, mode := range modes {
			t.Run(mode.name, func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_767_000_000, 0))
				const shardID uint32 = 101

				// Build primary with a committed key.
				pWAL, err := wal.Open(sim.NewSimFS(sim.NewRand(1011)), wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				defer func() { _ = pWAL.Close() }()
				pCoord := wal.NewNodeWALCoordinator(pWAL, clk)
				defer func() { _ = pCoord.Close() }()
				pPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
				require.NoError(t, err)
				defer func() { _ = pPool.Close() }()
				prim, err := OpenKVGroup(KVGroupConfig{
					GroupID:  shardID,
					Clock:    clk,
					WALCoord: pCoord,
					MemDB:    pPool.DBForGroup(shardID),
					MetaFS:   sim.NewSimFS(sim.NewRand(1012)),
				})
				require.NoError(t, err)
				defer func() { _ = prim.Close() }()
				prim.Unfence(1)

				k, err := kvstore.NewKey([32]byte{1}, kvstore.KindValue, "ns", "k1")
				require.NoError(t, err)
				require.NoError(t, prim.WithTable(func(tbl *kvengine.Table) error {
					_, pErr := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("val-1")})
					return pErr
				}))
				term, snapLSN, _, prefixHash := prim.WALState()
				require.Greater(t, snapLSN, uint64(0))
				require.NoError(t, prim.FlushForSnapshot(ctx, snapLSN, 0))

				// Follower with fault-injectable metaFS.
				fWALFS := sim.NewSimFS(sim.NewRand(1013))
				fMetaRaw := sim.NewSimFS(sim.NewRand(1014))
				fMetaFault := &markerFaultFileStore{SimFS: fMetaRaw}

				openFollower := func(meta sys.FileStore) (*wal.WAL, *wal.NodeWALCoordinator, *pebblepool.MemPool, *KVGroup) {
					w, wErr := wal.Open(fWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
					require.NoError(t, wErr)
					c := wal.NewNodeWALCoordinator(w, clk)
					mp, mpErr := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
					require.NoError(t, mpErr)
					sh, sErr := OpenKVGroup(KVGroupConfig{
						GroupID:     shardID,
						Clock:       clk,
						WALCoord:    c,
						MemDB:       mp.DBForGroup(shardID),
						MetaFS:      meta,
						StartFenced: true,
					})
					require.NoError(t, sErr)
					return w, c, mp, sh
				}

				fWAL, fCoord, fPool, foll := openFollower(fMetaFault)
				actualLSN := transferAllSnapshotFiles(t, prim, foll, snapLSN)
				require.Equal(t, snapLSN, actualLSN)

				fMetaFault.arm(mode.failNextWrites, mode.failAllWrites)
				err = foll.ResetFromSnapshot(term, snapLSN, prefixHash)
				require.Error(t, err)
				require.True(t, fMetaFault.markerUnlinked, "RemoveInstallMarker must have unlinked install.inprogress")

				foll.AbortSnapshotInstall()
				hasMarker, mErr := installmarker.Has(fMetaRaw)
				require.NoError(t, mErr)
				if !mode.failAllWrites {
					require.True(t, hasMarker, "KV_MemFS AbortSnapshotInstall must restore install.inprogress before wiping")
				}
				require.NoError(t, foll.Close())
				require.NoError(t, fPool.Close())
				require.NoError(t, fCoord.Close())
				require.NoError(t, fWAL.Close())

				// Clear faults and reopen.
				fMetaFault.clear()
				fWAL2, fCoord2, fPool2, foll2 := openFollower(fMetaRaw)
				defer func() {
					_ = foll2.Close()
					_ = fPool2.Close()
					_ = fCoord2.Close()
					_ = fWAL2.Close()
				}()

				if !mode.failAllWrites {
					require.True(t, foll2.NeedsCatchup(), "KV_MemFS must reopen in NeedsCatchup when abort restored marker")
				} else {
					require.False(t, foll2.NeedsCatchup(), "KV_MemFS must preserve snapshot at snapLSN when abort cannot restore marker")
					foll2.Unfence(term)
					var got []byte
					require.NoError(t, foll2.WithTable(func(tbl *kvengine.Table) error {
						_, val, gErr := tbl.Get(ctx, k, nil)
						if gErr != nil {
							return gErr
						}
						got = append([]byte(nil), val...)
						return nil
					}))
					require.Equal(t, []byte("val-1"), got)
				}
			})
		}
	})

	// 2. KV (PebbleKVSnapshotter)
	t.Run("KV_Pebble", func(t *testing.T) {
		for _, mode := range modes {
			t.Run(mode.name, func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_767_010_000, 0))
				const shardID uint32 = 102

				pWAL, err := wal.Open(sim.NewSimFS(sim.NewRand(1021)), wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				defer func() { _ = pWAL.Close() }()
				pCoord := wal.NewNodeWALCoordinator(pWAL, clk)
				defer func() { _ = pCoord.Close() }()
				pFS := vfs.NewMem()
				pPool, err := pebblepool.Open(pebblepool.PoolConfig{
					Dir:           "/p/kvpool",
					FS:            pFS,
					Class:         pebblepool.ClassKV,
					NumDBs:        1,
					MemTableBytes: 256 << 10,
					Clock:         clk,
				})
				require.NoError(t, err)
				defer func() { _ = pPool.Close() }()
				prim, err := OpenKVGroup(KVGroupConfig{
					GroupID:     shardID,
					Clock:       clk,
					WALCoord:    pCoord,
					PebbleDB:    pPool.DBForGroup(shardID),
					PebbleFS:    pFS,
					SnapshotDir: "/p/kv",
				})
				require.NoError(t, err)
				defer func() { _ = prim.Close() }()
				prim.Unfence(1)

				k, err := kvstore.NewKey([32]byte{2}, kvstore.KindValue, "ns", "k-peb")
				require.NoError(t, err)
				require.NoError(t, prim.WithTable(func(tbl *kvengine.Table) error {
					_, pErr := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("val-peb")})
					return pErr
				}))
				term, snapLSN, _, prefixHash := prim.WALState()
				require.NoError(t, prim.FlushForSnapshot(ctx, snapLSN, 0))

				fWALFS := sim.NewSimFS(sim.NewRand(1022))
				fRawVFS := vfs.NewMem()
				fFaultVFS := &markerFaultVFS{FS: fRawVFS}

				openFollower := func(fs vfs.FS) (*wal.WAL, *wal.NodeWALCoordinator, *pebblepool.Pool, *KVGroup) {
					w, wErr := wal.Open(fWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
					require.NoError(t, wErr)
					c := wal.NewNodeWALCoordinator(w, clk)
					pool, pErr := pebblepool.Open(pebblepool.PoolConfig{
						Dir:           "/f/kvpool",
						FS:            fs,
						Class:         pebblepool.ClassKV,
						NumDBs:        1,
						MemTableBytes: 256 << 10,
						Clock:         clk,
					})
					require.NoError(t, pErr)
					sh, oErr := OpenKVGroup(KVGroupConfig{
						GroupID:     shardID,
						Clock:       clk,
						WALCoord:    c,
						PebbleDB:    pool.DBForGroup(shardID),
						PebbleFS:    fs,
						SnapshotDir: "/f/kv",
						StartFenced: true,
					})
					require.NoError(t, oErr)
					return w, c, pool, sh
				}

				fWAL, fCoord, fPool, foll := openFollower(fFaultVFS)
				actualLSN := transferAllSnapshotFiles(t, prim, foll, snapLSN)
				require.Equal(t, snapLSN, actualLSN)

				fFaultVFS.arm(mode.failNextWrites, mode.failAllWrites)
				err = foll.ResetFromSnapshot(term, snapLSN, prefixHash)
				require.Error(t, err)
				require.True(t, fFaultVFS.markerUnlinked, "RemoveInstallMarker must have unlinked install.inprogress")

				foll.AbortSnapshotInstall()
				hasMarker, mErr := installmarker.HasVFS(fRawVFS, "/f/kv.marker")
				require.NoError(t, mErr)
				if !mode.failAllWrites {
					require.True(t, hasMarker, "KV_Pebble AbortSnapshotInstall must restore install.inprogress before wiping")
				}
				require.NoError(t, foll.Close())
				require.NoError(t, fPool.Close())
				require.NoError(t, fCoord.Close())
				require.NoError(t, fWAL.Close())

				fFaultVFS.clear()
				fWAL2, fCoord2, fPool2, foll2 := openFollower(fRawVFS)
				defer func() {
					_ = foll2.Close()
					_ = fPool2.Close()
					_ = fCoord2.Close()
					_ = fWAL2.Close()
				}()

				if !mode.failAllWrites {
					require.True(t, foll2.NeedsCatchup(), "KV_Pebble must reopen in NeedsCatchup when abort restored marker")
				} else {
					require.False(t, foll2.NeedsCatchup(), "KV_Pebble must preserve snapshot at snapLSN when abort cannot restore marker")
					foll2.Unfence(term)
					var got []byte
					require.NoError(t, foll2.WithTable(func(tbl *kvengine.Table) error {
						_, val, gErr := tbl.Get(ctx, k, nil)
						if gErr != nil {
							return gErr
						}
						got = append([]byte(nil), val...)
						return nil
					}))
					require.Equal(t, []byte("val-peb"), got)
				}
			})
		}
	})

	// 3. Idem (in-memory + SnapFS)
	t.Run("Idem_MemSnapFS", func(t *testing.T) {
		for _, mode := range modes {
			t.Run(mode.name, func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_767_020_000, 0))
				const shardID uint32 = 103
				wantRun := ulid.Make()

				pWAL, err := wal.Open(sim.NewSimFS(sim.NewRand(1031)), wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				defer func() { _ = pWAL.Close() }()
				pCoord := wal.NewNodeWALCoordinator(pWAL, clk)
				defer func() { _ = pCoord.Close() }()
				prim, err := NewIdemStore(IdemStoreConfig{
					ShardID:    shardID,
					Clock:      clk,
					WALCoord:   pCoord,
					SnapFS:     sim.NewSimFS(sim.NewRand(1032)),
					DefaultTTL: time.Hour,
				})
				require.NoError(t, err)
				defer func() { _ = prim.Close() }()
				prim.Unfence(1)

				_, status, err := prim.Claim(ctx, "acct1", "idem-k1", wantRun, time.Hour)
				require.NoError(t, err)
				require.Equal(t, IdemClaimCreated, status)
				term, snapLSN, _, prefixHash := prim.WALState()
				require.Greater(t, snapLSN, uint64(0))
				require.NoError(t, prim.FileSnapshotStore().FlushForSnapshot(ctx, snapLSN, 0))

				fWALFS := sim.NewSimFS(sim.NewRand(1033))
				fSnapRaw := sim.NewSimFS(sim.NewRand(1034))
				fSnapFault := &markerFaultFileStore{SimFS: fSnapRaw}

				openFollower := func(snapFS sys.FileStore) (*wal.WAL, *wal.NodeWALCoordinator, *IdemStore) {
					w, wErr := wal.Open(fWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
					require.NoError(t, wErr)
					c := wal.NewNodeWALCoordinator(w, clk)
					st, sErr := NewIdemStore(IdemStoreConfig{
						ShardID:     shardID,
						Clock:       clk,
						WALCoord:    c,
						SnapFS:      snapFS,
						DefaultTTL:  time.Hour,
						StartFenced: true,
					})
					require.NoError(t, sErr)
					return w, c, st
				}

				fWAL, fCoord, foll := openFollower(fSnapFault)
				fSnap := foll.FileSnapshotStore()
				actualLSN := transferAllSnapshotFiles(t, prim.FileSnapshotStore(), fSnap, snapLSN)
				require.Equal(t, snapLSN, actualLSN)

				fSnapFault.arm(mode.failNextWrites, mode.failAllWrites)
				err = fSnap.ResetFromSnapshot(term, snapLSN, prefixHash)
				require.Error(t, err)
				require.True(t, fSnapFault.markerUnlinked)

				fSnap.AbortSnapshotInstall()
				hasMarker, mErr := installmarker.Has(fSnapRaw)
				require.NoError(t, mErr)
				if !mode.failAllWrites {
					require.True(t, hasMarker, "Idem_MemSnapFS AbortSnapshotInstall must restore install.inprogress before wiping")
				}
				require.NoError(t, foll.Close())
				require.NoError(t, fCoord.Close())
				require.NoError(t, fWAL.Close())

				fSnapFault.clear()
				fWAL2, fCoord2, foll2 := openFollower(fSnapRaw)
				defer func() {
					_ = foll2.Close()
					_ = fCoord2.Close()
					_ = fWAL2.Close()
				}()

				if !mode.failAllWrites {
					require.True(t, foll2.NeedsCatchup(), "Idem_MemSnapFS must reopen in NeedsCatchup when abort restored marker")
				} else {
					require.False(t, foll2.NeedsCatchup(), "Idem_MemSnapFS must preserve snapshot at snapLSN when abort cannot restore marker")
					foll2.Unfence(term)
					gotRun, st, lErr := foll2.LookupContext(ctx, "acct1", "idem-k1")
					require.NoError(t, lErr)
					require.Equal(t, IdemClaimExists, st, "Idem_MemSnapFS snapshot key must not be silently lost")
					require.Equal(t, wantRun, gotRun)
				}
			})
		}
	})

	// 4. Idem (Pebble)
	t.Run("Idem_Pebble", func(t *testing.T) {
		for _, mode := range modes {
			t.Run(mode.name, func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_767_030_000, 0))
				const shardID uint32 = 104
				wantRun := ulid.Make()

				pWAL, err := wal.Open(sim.NewSimFS(sim.NewRand(1041)), wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				defer func() { _ = pWAL.Close() }()
				pCoord := wal.NewNodeWALCoordinator(pWAL, clk)
				defer func() { _ = pCoord.Close() }()
				prim, err := NewIdemStore(IdemStoreConfig{
					ShardID:    shardID,
					Clock:      clk,
					WALCoord:   pCoord,
					PebbleDir:  "/p/idem",
					PebbleFS:   vfs.NewMem(),
					DefaultTTL: time.Hour,
				})
				require.NoError(t, err)
				defer func() { _ = prim.Close() }()
				prim.Unfence(1)

				_, status, err := prim.Claim(ctx, "acct1", "idem-peb", wantRun, time.Hour)
				require.NoError(t, err)
				require.Equal(t, IdemClaimCreated, status)
				term, snapLSN, _, prefixHash := prim.WALState()
				require.NoError(t, prim.FileSnapshotStore().FlushForSnapshot(ctx, snapLSN, 0))

				fWALFS := sim.NewSimFS(sim.NewRand(1042))
				fRawVFS := vfs.NewMem()
				fFaultVFS := &markerFaultVFS{FS: fRawVFS}

				openFollower := func(fs vfs.FS) (*wal.WAL, *wal.NodeWALCoordinator, *IdemStore) {
					w, wErr := wal.Open(fWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
					require.NoError(t, wErr)
					c := wal.NewNodeWALCoordinator(w, clk)
					st, sErr := NewIdemStore(IdemStoreConfig{
						ShardID:     shardID,
						Clock:       clk,
						WALCoord:    c,
						PebbleDir:   "/f/idem",
						PebbleFS:    fs,
						DefaultTTL:  time.Hour,
						StartFenced: true,
					})
					require.NoError(t, sErr)
					return w, c, st
				}

				fWAL, fCoord, foll := openFollower(fFaultVFS)
				fSnap := foll.FileSnapshotStore()
				actualLSN := transferAllSnapshotFiles(t, prim.FileSnapshotStore(), fSnap, snapLSN)
				require.Equal(t, snapLSN, actualLSN)

				fFaultVFS.arm(mode.failNextWrites, mode.failAllWrites)
				err = fSnap.ResetFromSnapshot(term, snapLSN, prefixHash)
				require.Error(t, err)
				require.True(t, fFaultVFS.markerUnlinked)

				fSnap.AbortSnapshotInstall()
				hasMarker, mErr := installmarker.HasVFS(fRawVFS, "/f/idem.marker")
				require.NoError(t, mErr)
				if !mode.failAllWrites {
					require.True(t, hasMarker, "Idem_Pebble AbortSnapshotInstall must restore install.inprogress before wiping")
				}
				require.NoError(t, foll.Close())
				require.NoError(t, fCoord.Close())
				require.NoError(t, fWAL.Close())

				fFaultVFS.clear()
				fWAL2, fCoord2, foll2 := openFollower(fRawVFS)
				defer func() {
					_ = foll2.Close()
					_ = fCoord2.Close()
					_ = fWAL2.Close()
				}()

				if !mode.failAllWrites {
					require.True(t, foll2.NeedsCatchup(), "Idem_Pebble must reopen in NeedsCatchup when abort restored marker")
				} else {
					require.False(t, foll2.NeedsCatchup(), "Idem_Pebble must preserve snapshot at snapLSN when abort cannot restore marker")
					foll2.Unfence(term)
					gotRun, st, lErr := foll2.LookupContext(ctx, "acct1", "idem-peb")
					require.NoError(t, lErr)
					require.Equal(t, IdemClaimExists, st, "Idem_Pebble snapshot key must not be silently lost")
					require.Equal(t, wantRun, gotRun)
				}
			})
		}
	})

	// 5. Queue (ColdQueueStore + QueueShard)
	t.Run("Queue_Cold", func(t *testing.T) {
		for _, mode := range modes {
			t.Run(mode.name, func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_767_040_000, 0))
				const shardID uint32 = 105
				vshard := coldqueue.VShardID(shardID)

				pWAL, err := wal.Open(sim.NewSimFS(sim.NewRand(1051)), wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				defer func() { _ = pWAL.Close() }()
				pCoord := wal.NewNodeWALCoordinator(pWAL, clk)
				defer func() { _ = pCoord.Close() }()
				pCold, err := coldqueue.Open(coldqueue.Options{
					FS:     sim.NewSimFS(sim.NewRand(1052)),
					Clock:  clk,
					SyncIO: true,
				})
				require.NoError(t, err)
				prim, err := OpenQueueShard(QueueShardConfig{
					ShardID:   shardID,
					VShard:    vshard,
					Clock:     clk,
					WALCoord:  pCoord,
					ColdStore: pCold,
				})
				require.NoError(t, err)
				defer func() { _ = prim.Close() }()
				prim.Unfence(1)

				ptr := queue.PointerKey{
					Scope:     queue.ScopePath{L1: [16]byte{1}, L2: [16]byte{2}, L3: [16]byte{3}, L4: [16]byte{4}},
					BucketVer: 1,
					BucketID:  1,
					KeyHash:   1,
				}
				var enqResp queue.EnqueueResp
				require.NoError(t, prim.WithTable(func(tbl *queueengine.Table) error {
					var eErr error
					enqResp, eErr = tbl.Enqueue(ctx, queue.EnqueueReq{
						Pointer: ptr,
						ItemID:  []byte("item-1"),
						GroupID: [16]byte{2},
						AtMS:    clk.Now().UnixMilli(),
						Payload: []byte("payload-q1"),
					})
					return eErr
				}))
				term, snapLSN, _, prefixHash := prim.WALState()
				require.Greater(t, snapLSN, uint64(0))
				require.NoError(t, prim.FlushForSnapshot(ctx, snapLSN, 0))

				fWALFS := sim.NewSimFS(sim.NewRand(1053))
				fColdRaw := sim.NewSimFS(sim.NewRand(1054))
				fColdFault := &markerFaultFileStore{SimFS: fColdRaw}

				openFollower := func(coldFS sys.FileStore) (*wal.WAL, *wal.NodeWALCoordinator, *QueueShard) {
					w, wErr := wal.Open(fWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
					require.NoError(t, wErr)
					c := wal.NewNodeWALCoordinator(w, clk)
					cs, csErr := coldqueue.Open(coldqueue.Options{
						FS:     coldFS,
						Clock:  clk,
						SyncIO: true,
					})
					require.NoError(t, csErr)
					qs, qErr := OpenQueueShard(QueueShardConfig{
						ShardID:     shardID,
						VShard:      vshard,
						Clock:       clk,
						WALCoord:    c,
						ColdStore:   cs,
						StartFenced: true,
					})
					require.NoError(t, qErr)
					return w, c, qs
				}

				fWAL, fCoord, foll := openFollower(fColdFault)
				actualLSN := transferAllSnapshotFiles(t, prim, foll, snapLSN)
				require.Equal(t, snapLSN, actualLSN)

				fColdFault.arm(mode.failNextWrites, mode.failAllWrites)
				err = foll.ResetFromSnapshot(term, snapLSN, prefixHash)
				require.Error(t, err)
				require.True(t, fColdFault.markerUnlinked)

				foll.AbortSnapshotInstall()
				hasMarker, mErr := installmarker.Has(fColdRaw)
				require.NoError(t, mErr)
				if !mode.failAllWrites {
					require.True(t, hasMarker, "Queue_Cold AbortSnapshotInstall must restore install.inprogress before wiping")
				}
				require.NoError(t, foll.Close())
				require.NoError(t, fCoord.Close())
				require.NoError(t, fWAL.Close())

				fColdFault.clear()
				fWAL2, fCoord2, foll2 := openFollower(fColdRaw)
				defer func() {
					_ = foll2.Close()
					_ = fCoord2.Close()
					_ = fWAL2.Close()
				}()

				if !mode.failAllWrites {
					require.True(t, foll2.NeedsCatchup(), "Queue_Cold must reopen in NeedsCatchup when abort restored marker")
				} else {
					require.False(t, foll2.NeedsCatchup(), "Queue_Cold must preserve snapshot at snapLSN when abort cannot restore marker")
					foll2.Unfence(term)
					var gotPayload []byte
					require.NoError(t, foll2.WithTable(func(tbl *queueengine.Table) error {
						it, gErr := tbl.GetItem(ctx, enqResp.ItemIDHash)
						if gErr != nil {
							return gErr
						}
						gotPayload = append([]byte(nil), it.Payload...)
						return nil
					}))
					require.Equal(t, []byte("payload-q1"), gotPayload, "Queue_Cold snapshot item must not be silently lost")
				}
			})
		}
	})

	// 6. Run (record/engine.Engine with cold store + run.cut)
	t.Run("Run_Cold", func(t *testing.T) {
		for _, mode := range modes {
			t.Run(mode.name, func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_767_050_000, 0))
				const shardID uint32 = 106
				runID := ulid.Make()

				prim, err := engine.New(
					engine.WithShardID(shardID),
					engine.WithClock(clk),
					engine.WithWALStore(sim.NewSimFS(sim.NewRand(1061))),
					engine.WithColdStore(sim.NewSimFS(sim.NewRand(1062))),
					engine.WithKeyTTL(time.Hour),
					engine.WithArenaBytes(4<<20),
				)
				require.NoError(t, err)
				defer func() { _ = prim.Close() }()

				_, err = prim.CreateRecord(ctx, record.CreateRecordReq{
					ID: runID,
					Meta: record.RecordMeta{
						ID:           runID,
						AuxVersion:   2,
						StartedAtSet: true,
						StartedAtMS:  clk.Now().UnixMilli(),
					},
					Events: [][]byte{[]byte(`{"name":"p0"}`)},
					Keys:   record.RecordKeys{LocalKeys: []record.Key128{{1}}},
				})
				require.NoError(t, err)
				require.NoError(t, prim.FlushRun(runID))
				require.NoError(t, prim.SealActiveColdBlock())
				term, snapLSN, _, prefixHash := prim.WALState()
				require.Greater(t, snapLSN, uint64(0))
				primSnap := NewRunEngineSnapshot(prim)
				require.NoError(t, primSnap.FlushForSnapshot(ctx, snapLSN, 0))

				fWALFS := sim.NewSimFS(sim.NewRand(1063))
				fColdRaw := sim.NewSimFS(sim.NewRand(1064))
				fColdFault := &markerFaultFileStore{SimFS: fColdRaw}

				openFollower := func(coldFS sys.FileStore) *engine.Engine {
					eng, oErr := engine.New(
						engine.WithShardID(shardID),
						engine.WithClock(clk),
						engine.WithWALStore(fWALFS),
						engine.WithColdStore(coldFS),
						engine.WithKeyTTL(time.Hour),
						engine.WithArenaBytes(4<<20),
					)
					require.NoError(t, oErr)
					return eng
				}

				foll := openFollower(fColdFault)
				_, _, _, err = foll.Fence()
				require.NoError(t, err)
				follSnap := NewRunEngineSnapshot(foll)
				actualLSN := transferAllSnapshotFiles(t, primSnap, follSnap, snapLSN)
				require.Equal(t, snapLSN, actualLSN)

				fColdFault.arm(mode.failNextWrites, mode.failAllWrites)
				err = follSnap.ResetFromSnapshot(term, snapLSN, prefixHash)
				require.Error(t, err)
				require.True(t, fColdFault.markerUnlinked)

				follSnap.AbortSnapshotInstall()
				hasMarker, mErr := installmarker.Has(fColdRaw)
				require.NoError(t, mErr)
				if !mode.failAllWrites {
					require.True(t, hasMarker, "Run_Cold AbortSnapshotInstall must restore install.inprogress before wiping")
				}
				require.NoError(t, foll.Close())

				fColdFault.clear()
				foll2 := openFollower(fColdRaw)
				defer func() { _ = foll2.Close() }()

				if !mode.failAllWrites {
					require.True(t, foll2.NeedsCatchup(), "Run_Cold must reopen in NeedsCatchup when abort restored marker")
				} else {
					require.False(t, foll2.NeedsCatchup(), "Run_Cold must preserve snapshot at snapLSN when abort cannot restore marker")
					ok, eErr := foll2.RecordExists(ctx, runID)
					require.NoError(t, eErr)
					require.True(t, ok, "Run_Cold snapshot run must not be silently lost")
				}
			})
		}
	})
}

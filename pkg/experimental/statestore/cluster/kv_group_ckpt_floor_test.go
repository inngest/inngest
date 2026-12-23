package cluster

import (
	"errors"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

type kvMemSnapFaultFS struct {
	sys.FileStore
	errPtr *atomic.Pointer[error]
}

func (f *kvMemSnapFaultFS) Open(name string) (sys.File, error) {
	if strings.HasPrefix(name, kvGroupMemSnapTmpName) {
		if ep := f.errPtr.Load(); ep != nil && *ep != nil {
			return nil, *ep
		}
	}
	return f.FileStore.Open(name)
}

// TestKVGroupMemPoolFirstWALFloorAfterReopen reproduces A16 Part 1:
// closing and reopening a MemPool-backed KVGroup in the same process while its
// writes are unflushed in MemDB (and wal.ckpt has no entry yet) publishes
// AppliedGroupLSN+1 as the WAL checkpoint floor. If PersistCheckpoints saves
// that floor before MemDB is flushed and kvgroup.memsnap is persisted, a
// subsequent power loss (fresh MemPool or MemDB.Crash) causes recovery to see
// a WAL gap and wipe the group.
func TestKVGroupMemPoolFirstWALFloorAfterReopen(t *testing.T) {
	const (
		groupID = uint32(1)
		pid     = partition.PartitionID(84)
	)
	for _, tc := range []struct {
		name      string
		useMetaFS bool
	}{
		{name: "with_metaFS_power_loss_fresh_mempool", useMetaFS: true},
		{name: "without_metaFS_memdb_crash", useMetaFS: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			clk := newOffsetWallClock()
			walFS := sim.NewSimFS(sim.NewRand(5410))
			var metaFS *sim.SimFS
			if tc.useMetaFS {
				metaFS = sim.NewSimFS(sim.NewRand(5411))
			}

			openWAL := func() (*wal.NodeWALCoordinator, func()) {
				w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				wc := wal.NewNodeWALCoordinator(w, clk)
				return wc, func() { _ = wc.Close() }
			}
			openPool := func() *pebblepool.MemPool {
				p, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
				require.NoError(t, err)
				return p
			}
			openGroup := func(wc *wal.NodeWALCoordinator, mp *pebblepool.MemPool) *KVGroup {
				cfg := KVGroupConfig{
					GroupID:  groupID,
					NodeID:   "n1",
					Clock:    clk,
					WALCoord: wc,
					MemDB:    mp.DBForGroup(groupID),
				}
				if metaFS != nil {
					cfg.MetaFS = metaFS
				}
				g, err := OpenKVGroup(cfg)
				require.NoError(t, err)
				return g
			}

			wc, closeWAL := openWAL()
			mp := openPool()
			g := openGroup(wc, mp)

			g.meta.RecordCPKnownEpoch(pid, 1)
			require.NoError(t, g.InitPartition(ctx, pid, 1))
			g.meta.RecordCPActivatedEpoch(pid, 1)
			_, err := g.ensurePartition(ctx, pid, 1, true, 1)
			require.NoError(t, err)
			k := kvTestKey(t, kvstore.KindValue, "p", "k")
			_, err = g.partition(pid).tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("v")})
			require.NoError(t, err)
			require.NoError(t, g.PersistAndApplyCommitted())
			require.Zero(t, g.wal.Checkpoint(groupID), "no WAL floor is saved before the reopen")
			require.NoError(t, g.Close())

			// Reopen in the same process on the shared MemPool while wal.ckpt has no entry.
			g = openGroup(wc, mp)
			require.NoError(t, wc.PersistCheckpoints())
			require.Greater(t, g.wal.Checkpoint(groupID), uint64(1))

			// Simulate abrupt power loss.
			require.NoError(t, g.Close())
			closeWAL()
			walFS.Crash(sim.PowerLossDropAll)
			if tc.useMetaFS {
				metaFS.Crash(sim.PowerLossDropAll)
				_ = mp.Close()
				mp = openPool() // fresh empty MemPool after process reboot
			} else {
				require.NoError(t, mp.DBForGroup(groupID).Crash())
			}

			wc, closeWAL = openWAL()
			defer closeWAL()
			defer func() { _ = mp.Close() }()
			g = openGroup(wc, mp)
			defer func() { _ = g.Close() }()

			require.False(t, g.NeedsCatchup(), "recovery deleted the state of the MemPool KV group")
			_, v, err := g.partition(pid).tbl.Get(ctx, k, nil)
			require.NoError(t, err)
			require.Equal(t, []byte("v"), v)
		})
	}
}

// TestKVGroupMemPoolReopenFailsClosedOnMemSnapENOSPC verifies that if
// persisting kvgroup.memsnap hits ENOSPC during a same-process reopen with
// wal.ckpt == 0, OpenKVGroup fails closed without advancing the WAL floor or
// deleting state, and a subsequent reopen once space returns survives power loss.
func TestKVGroupMemPoolReopenFailsClosedOnMemSnapENOSPC(t *testing.T) {
	const (
		groupID = uint32(1)
		pid     = partition.PartitionID(84)
	)
	ctx := t.Context()
	clk := newOffsetWallClock()
	walFS := sim.NewSimFS(sim.NewRand(5420))
	rawMetaFS := sim.NewSimFS(sim.NewRand(5421))
	var snapErr atomic.Pointer[error]
	metaFS := &kvMemSnapFaultFS{FileStore: rawMetaFS, errPtr: &snapErr}

	openWAL := func() (*wal.NodeWALCoordinator, func()) {
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		return wc, func() { _ = wc.Close() }
	}
	openPool := func() *pebblepool.MemPool {
		p, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		return p
	}
	openGroup := func(wc *wal.NodeWALCoordinator, mp *pebblepool.MemPool) (*KVGroup, error) {
		return OpenKVGroup(KVGroupConfig{
			GroupID:  groupID,
			NodeID:   "n1",
			Clock:    clk,
			WALCoord: wc,
			MemDB:    mp.DBForGroup(groupID),
			MetaFS:   metaFS,
		})
	}

	wc, closeWAL := openWAL()
	mp := openPool()
	g, err := openGroup(wc, mp)
	require.NoError(t, err)

	g.meta.RecordCPKnownEpoch(pid, 1)
	require.NoError(t, g.InitPartition(ctx, pid, 1))
	g.meta.RecordCPActivatedEpoch(pid, 1)
	_, err = g.ensurePartition(ctx, pid, 1, true, 1)
	require.NoError(t, err)
	k := kvTestKey(t, kvstore.KindValue, "p", "enospc")
	_, err = g.partition(pid).tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("safe")})
	require.NoError(t, err)
	require.NoError(t, g.PersistAndApplyCommitted())
	require.NoError(t, g.Close())

	// Fail kvgroup.memsnap persistence with ENOSPC on reopen.
	enospc := errors.Join(syscall.ENOSPC)
	snapErr.Store(&enospc)
	_, err = openGroup(wc, mp)
	require.ErrorIs(t, err, syscall.ENOSPC)
	require.NoError(t, wc.PersistCheckpoints())
	require.Zero(t, wc.WAL().Checkpoint(groupID), "failed reopen must not advance wal.ckpt")

	// Clear ENOSPC; reopen persists kvgroup.memsnap and survives power loss.
	snapErr.Store(nil)
	g, err = openGroup(wc, mp)
	require.NoError(t, err)
	require.NoError(t, wc.PersistCheckpoints())
	require.Greater(t, g.wal.Checkpoint(groupID), uint64(1))
	require.NoError(t, g.Close())
	closeWAL()
	walFS.Crash(sim.PowerLossDropAll)
	rawMetaFS.Crash(sim.PowerLossDropAll)
	_ = mp.Close()

	mp = openPool()
	defer func() { _ = mp.Close() }()
	wc, closeWAL = openWAL()
	defer closeWAL()
	g, err = openGroup(wc, mp)
	require.NoError(t, err)
	defer func() { _ = g.Close() }()
	require.False(t, g.NeedsCatchup(), "recovery deleted the state of the MemPool KV group")
	_, v, err := g.partition(pid).tbl.Get(ctx, k, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("safe"), v)
}

// TestKVGroupMemPoolRecoverPersistsPartitionLSNAheadOfGroupMeta verifies P2-1:
// when a MemPool-backed KVGroup reopens with wal.ckpt == 0 and a partition's
// rawEng.AppliedLSN() exceeds gm.AppliedGroupLSN, Recover flushes MemDB and
// persists kvgroup.memsnap at the scanned recoveredLSN so a subsequent power
// loss after PersistCheckpoints does not see a WAL gap.
func TestKVGroupMemPoolRecoverPersistsPartitionLSNAheadOfGroupMeta(t *testing.T) {
	const (
		groupID = uint32(1)
		pid     = partition.PartitionID(85)
	)
	ctx := t.Context()
	clk := newOffsetWallClock()
	walFS := sim.NewSimFS(sim.NewRand(5430))
	metaFS := sim.NewSimFS(sim.NewRand(5431))

	openWAL := func() (*wal.NodeWALCoordinator, func()) {
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		return wc, func() { _ = wc.Close() }
	}
	openPool := func() *pebblepool.MemPool {
		p, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		return p
	}
	openGroup := func(wc *wal.NodeWALCoordinator, mp *pebblepool.MemPool) *KVGroup {
		g, err := OpenKVGroup(KVGroupConfig{
			GroupID:  groupID,
			NodeID:   "n1",
			Clock:    clk,
			WALCoord: wc,
			MemDB:    mp.DBForGroup(groupID),
			MetaFS:   metaFS,
		})
		require.NoError(t, err)
		return g
	}

	wc, closeWAL := openWAL()
	mp := openPool()
	g := openGroup(wc, mp)

	g.meta.RecordCPKnownEpoch(pid, 1)
	require.NoError(t, g.InitPartition(ctx, pid, 1))
	g.meta.RecordCPActivatedEpoch(pid, 1)
	_, err := g.ensurePartition(ctx, pid, 1, true, 1)
	require.NoError(t, err)
	k := kvTestKey(t, kvstore.KindValue, "p", "ahead")
	_, err = g.partition(pid).tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("v-ahead")})
	require.NoError(t, err)
	require.NoError(t, g.PersistAndApplyCommitted())
	partLSN := g.partition(pid).rawEng.AppliedLSN()
	require.Greater(t, partLSN, uint64(1))
	// Simulate gm.AppliedGroupLSN lagging behind p.rawEng.AppliedLSN() before reopen.
	require.NoError(t, mp.DBForGroup(groupID).SetGroupAppliedLSN(groupID, partLSN-1))
	require.NoError(t, g.Close())

	// Reopen on same MemPool with wal.ckpt == 0: Recover must scan partition
	// AppliedLSN (partLSN), raise group AppliedLSN, flush MemDB, and persist
	// kvgroup.memsnap at partLSN.
	g = openGroup(wc, mp)
	require.NoError(t, wc.PersistCheckpoints())
	require.Equal(t, partLSN+1, g.wal.Checkpoint(groupID))
	require.NoError(t, g.Close())

	// Abrupt power loss -> fresh MemPool reboot!
	closeWAL()
	walFS.Crash(sim.PowerLossDropAll)
	metaFS.Crash(sim.PowerLossDropAll)
	_ = mp.Close()

	mp = openPool()
	defer func() { _ = mp.Close() }()
	wc, closeWAL = openWAL()
	defer closeWAL()
	g = openGroup(wc, mp)
	defer func() { _ = g.Close() }()

	require.False(t, g.NeedsCatchup(), "recovery deleted the state of the MemPool KV group")
	_, v, err := g.partition(pid).tbl.Get(ctx, k, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("v-ahead"), v)
}

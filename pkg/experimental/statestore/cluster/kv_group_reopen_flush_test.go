package cluster

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
)

// TestKVGroupFirstWALFloorAfterReopen closes and opens a KV group in the same
// process while its writes are only in the memtable of the shared pebble DB.
// the WAL floor that the open sets is saved, and then the power fails.
func TestKVGroupFirstWALFloorAfterReopen(t *testing.T) {
	const pid = partition.PartitionID(84)
	ctx := t.Context()
	d := newIdleCkptDisk(t, 5400, pebblepool.ClassKV)
	wc, db, closeDisk := d.open()
	open := func() *KVGroup {
		g, err := OpenKVGroup(KVGroupConfig{
			GroupID:     1,
			NodeID:      "n1",
			Clock:       d.clk,
			WALCoord:    wc,
			PebbleDB:    db,
			PebbleFS:    d.pebble,
			SnapshotDir: "shard-1/kv",
		})
		require.NoError(t, err)
		return g
	}
	g := open()
	g.meta.RecordCPKnownEpoch(pid, 1)
	require.NoError(t, g.InitPartition(ctx, pid, 1))
	g.meta.RecordCPActivatedEpoch(pid, 1)
	_, err := g.ensurePartition(ctx, pid, 1, true, 1)
	require.NoError(t, err)
	k := kvTestKey(t, kvstore.KindValue, "p", "k")
	_, err = g.partition(pid).tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("v")})
	require.NoError(t, err)
	require.NoError(t, g.PersistAndApplyCommitted())
	require.Zero(t, g.wal.Checkpoint(1), "no WAL floor is saved before the reopen")
	require.NoError(t, g.Close())

	g = open()
	require.NoError(t, wc.PersistCheckpoints())
	require.Greater(t, g.wal.Checkpoint(1), uint64(1))
	d.loseUnsyncedPebble()
	require.NoError(t, g.Close())
	closeDisk()

	wc, db, closeDisk = d.open()
	defer closeDisk()
	g = open()
	defer g.Close()
	require.False(t, g.NeedsCatchup(), "recovery deleted the state of the group")
	_, v, err := g.partition(pid).tbl.Get(ctx, k, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("v"), v)
}

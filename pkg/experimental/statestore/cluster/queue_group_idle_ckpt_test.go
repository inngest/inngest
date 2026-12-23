package cluster

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

// TestQueueGroupCrashAfterIdleCheckpoint checkpoints the group while its
// partition has no new records.  the WAL floor moves past the term barrier.
// then the partition applies new records, pebble flushes them, and each
// replica loses power before the next checkpoint.  recovery must replay the
// new records.  if it reports a gap instead, each replica deletes its state.
func TestQueueGroupCrashAfterIdleCheckpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	clk := newOffsetWallClock()
	c := newQV2CrashCluster(t, clk, nil)
	c.ctrl.Start(c.ctx)
	t.Cleanup(c.ctrl.Stop)
	tbl := c.coord.Table()
	sid := tbl.QueueShardIDs[0]
	ptr := makeQueuePointerForGroup(findQueueGroupForShard(t, tbl, sid, 0xC4A5), 1, 101)

	enqueue := func(from, to int) {
		for i := from; i < to; i++ {
			_, err := c.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "job-%02d", i),
				GroupID: qv2MakeULIDGroup(clk.NowMS()-60_000, 1),
				AtMS:    clk.NowMS(),
				Payload: fmt.Appendf(nil, "job-%02d", i),
			})
			require.NoError(t, err)
		}
	}
	// each replica must commit and apply the last record.
	settle := func() {
		queueTCPWaitUntil(t, 10*time.Second, "each replica applies the log", func() bool {
			var last uint64
			for _, id := range c.nodeOrder {
				last = max(last, c.nodes[id].QueueGroup(sid).Runtime().DurableLSN())
			}
			for _, id := range c.nodeOrder {
				qg := c.nodes[id].QueueGroup(sid)
				if qg.FlushPendingReplicatedContext(ctx) != nil || qg.AppliedGroupLSN.Load() < last {
					return false
				}
			}
			return true
		})
	}
	checkpoint := func() {
		settle()
		for _, id := range c.nodeOrder {
			require.NoError(t, c.nodes[id].QueueGroup(sid).ReclaimWALContext(ctx))
			for _, wc := range c.nodes[id].walCoords {
				require.NoError(t, wc.PersistCheckpoints())
			}
		}
	}
	restart := func() {
		for _, id := range c.nodeOrder {
			c.crashNode(id)
		}
		for _, id := range c.nodeOrder {
			c.reopenNode(id)
		}
	}

	enqueue(0, 5)
	checkpoint()
	restart()
	c.waitAllOpenAndSynced(20 * time.Second)
	// only the barrier of the new term is after the last partition checkpoint.
	checkpoint()

	enqueue(5, 10)
	settle()
	for _, id := range c.nodeOrder {
		_, err := c.nodes[id].QueueGroup(sid).flushDBContext(ctx)
		require.NoError(t, err)
	}
	restart()
	for _, id := range c.nodeOrder {
		require.False(t, c.nodes[id].Replica(sid).NeedsCatchup(), "replica on %s deleted its state", id)
	}
	c.waitAllOpenAndSynced(20 * time.Second)

	got := map[string]int{}
	queueTCPWaitUntil(t, 20*time.Second, "all jobs are claimed", func() bool {
		resp, err := c.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   32,
			LeaseTTLMS: 600_000,
			ClientID:   "w",
		})
		if err == nil {
			for _, it := range resp.Items {
				got[string(it.Payload)]++
			}
		}
		return len(got) == 10
	})
	for id, n := range got {
		require.Equal(t, 1, n, "job %s", id)
	}
}

// idleCkptDisk contains the files of one group across a power loss.
type idleCkptDisk struct {
	t        *testing.T
	clk      sys.Clock
	wal      *sim.SimFS
	pebble   *vfs.MemFS
	class    pebblepool.WorkloadClass
	coldFS   func(partition.PartitionID) (sys.FileStore, error)
	removeFS func(partition.PartitionID) error
}

func newIdleCkptDisk(t *testing.T, seed uint64, class pebblepool.WorkloadClass) *idleCkptDisk {
	d := &idleCkptDisk{
		t:      t,
		clk:    newOffsetWallClock(),
		wal:    sim.NewSimFS(sim.NewRand(seed)),
		pebble: vfs.NewCrashableMem(),
		class:  class,
	}
	d.coldFS, d.removeFS = newSimColdLogFSFactory(seed + 100)
	return d
}

func (d *idleCkptDisk) open() (*wal.NodeWALCoordinator, *pebblepool.DB, func()) {
	d.t.Helper()
	w, err := wal.Open(d.wal, wal.WithClock(d.clk), wal.WithPerShardLSN(true))
	require.NoError(d.t, err)
	wc := wal.NewNodeWALCoordinator(w, d.clk)
	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:           "pool",
		FS:            d.pebble,
		Class:         d.class,
		NumDBs:        1,
		MemTableBytes: 1 << 20,
		Clock:         d.clk,
	})
	require.NoError(d.t, err)
	return wc, pool.DBForGroup(1), func() {
		_ = pool.Close()
		_ = wc.Close()
	}
}

// loseUnsyncedPebble keeps only the pebble data that is on disk now.  a later
// close of the group writes to the old file system.
func (d *idleCkptDisk) loseUnsyncedPebble() {
	d.pebble = d.pebble.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
}

// freezeOnCheckpointCtx calls freeze once, when the checkpoint of a partition
// starts.  the group read the state of the partition before that.
type freezeOnCheckpointCtx struct {
	context.Context
	freeze func()
}

func (c *freezeOnCheckpointCtx) Err() error {
	if pc, _, _, ok := runtime.Caller(1); ok && c.freeze != nil &&
		strings.HasSuffix(runtime.FuncForPC(pc).Name(), "queue/engine.(*Partition).Checkpoint") {
		f := c.freeze
		c.freeze = nil
		f()
	}
	return c.Context.Err()
}

// reclaimAndSave checkpoints the group and writes its WAL floor to wal.ckpt.
// only a saved floor is there after a restart.
func reclaimAndSave(t *testing.T, reclaim func(context.Context) error, wc *wal.NodeWALCoordinator, ctx context.Context) {
	t.Helper()
	require.NoError(t, reclaim(ctx))
	require.NoError(t, wc.PersistCheckpoints())
}

// TestQueueGroupCrashAfterIdlePartitionCheckpoint moves the WAL floor past the
// last record of partition a.  then a applies one more record, pebble flushes
// it, and the process loses power before the next checkpoint.
func TestQueueGroupCrashAfterIdlePartitionCheckpoint(t *testing.T) {
	const (
		a = partition.PartitionID(uint64(DefaultQueuePartitionIDBase) + 1)
		b = partition.PartitionID(uint64(DefaultQueuePartitionIDBase) + 2)
	)
	freeze := func(t *testing.T, qg *QueueGroup, epoch partition.OwnershipEpoch) {
		_, err := qg.FreezePartition(t.Context(), PartFreezeReq{PartitionID: a, ExpectedEpoch: epoch})
		require.NoError(t, err)
	}
	unfreeze := func(t *testing.T, qg *QueueGroup, epoch partition.OwnershipEpoch) {
		_, err := qg.UnfreezePartition(t.Context(), PartUnfreezeReq{PartitionID: a, ExpectedEpoch: epoch, NewEpoch: epoch + 1})
		require.NoError(t, err)
		qg.meta.RecordCPKnownEpoch(a, epoch+1)
		p := qg.partition(a)
		p.Mu.Lock()
		p.CPActivatedEpoch = epoch + 1
		p.Mu.Unlock()
	}
	type enqueueFn func(pid partition.PartitionID, epoch partition.OwnershipEpoch, n int)

	for _, tc := range []struct {
		name string
		// idle returns the epoch of partition a after the checkpoint.
		idle func(t *testing.T, qg *QueueGroup, enqueue enqueueFn) partition.OwnershipEpoch
	}{
		{
			name: "busy_sibling",
			idle: func(t *testing.T, qg *QueueGroup, enqueue enqueueFn) partition.OwnershipEpoch {
				enqueue(b, 1, 5)
				reclaimAndSave(t, qg.ReclaimWALContext, qg.walCoord, t.Context())
				return 1
			},
		},
		{
			name: "frozen",
			idle: func(t *testing.T, qg *QueueGroup, enqueue enqueueFn) partition.OwnershipEpoch {
				freeze(t, qg, 1)
				reclaimAndSave(t, qg.ReclaimWALContext, qg.walCoord, t.Context())
				unfreeze(t, qg, 1)
				return 2
			},
		},
		{
			name: "frozen_during_checkpoint",
			idle: func(t *testing.T, qg *QueueGroup, enqueue enqueueFn) partition.OwnershipEpoch {
				// the new epoch makes the partition checkpoint write again.
				freeze(t, qg, 1)
				unfreeze(t, qg, 1)
				ctx := &freezeOnCheckpointCtx{Context: t.Context()}
				ctx.freeze = func() {
					// a follower applies this record without a checkpoint.
					seq := qg.partition(a).currentLastSeq()
					_, _, err := qg.stageAndCommitControlOp(t.Context(), a, 2, seq, partControlOp{
						Op:          partOpFreeze,
						FrozenEpoch: 2,
						FrozenAtSeq: seq,
					})
					require.NoError(t, err)
				}
				reclaimAndSave(t, qg.ReclaimWALContext, qg.walCoord, ctx)
				require.Nil(t, ctx.freeze)
				unfreeze(t, qg, 2)
				return 3
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newIdleCkptDisk(t, 5100, pebblepool.ClassQueue)
			open := func() (*QueueGroup, func()) {
				wc, db, closeDisk := d.open()
				qg, err := OpenQueueGroup(QueueGroupConfig{
					GroupID:              1,
					NodeID:               "n1",
					WALCoord:             wc,
					PebbleDB:             db,
					PebbleFS:             d.pebble,
					Clock:                d.clk,
					InitialRole:          queueengine.RolePrimary,
					ColdLogFSFactory:     d.coldFS,
					ColdLogRemoveFS:      d.removeFS,
					ColdLogDisableAdvise: true,
				})
				require.NoError(t, err)
				return qg, func() {
					_ = qg.Close()
					closeDisk()
				}
			}
			ptrs := map[partition.PartitionID]stqueue.PointerKey{
				a: makeQueuePointerForGroup(makeQueueV2Scope16(0xCA48, 1), 1, 1),
				b: makeQueuePointerForGroup(makeQueueV2Scope16(0xCA48, 2), 1, 2),
			}
			qg, stop := open()
			for pid := range ptrs {
				qg.meta.RecordCPKnownEpoch(pid, 1)
				require.NoError(t, qg.InitPartition(t.Context(), pid, 1))
				qg.meta.RecordCPActivatedEpoch(pid, 1)
				_, err := qg.ensurePartition(t.Context(), pid, 1, true, 1)
				require.NoError(t, err)
			}
			want := map[partition.PartitionID]int{}
			enqueue := func(pid partition.PartitionID, epoch partition.OwnershipEpoch, n int) {
				for range n {
					_, err := qg.Enqueue(t.Context(), pid, epoch, stqueue.EnqueueReq{
						Pointer: ptrs[pid],
						ItemID:  fmt.Appendf(nil, "job-%d-%d", pid, want[pid]),
						AtMS:    d.clk.Now().UnixMilli(),
					})
					require.NoError(t, err)
					want[pid]++
				}
			}

			enqueue(a, 1, 3)
			reclaimAndSave(t, qg.ReclaimWALContext, qg.walCoord, t.Context())
			epoch := tc.idle(t, qg, enqueue)
			require.Greater(t, qg.wal.Checkpoint(1), uint64(6), "the WAL floor is past the records of a")
			enqueue(a, epoch, 1)
			require.NoError(t, qg.FlushPendingReplicated())
			_, err := qg.flushDBContext(t.Context())
			require.NoError(t, err)
			d.loseUnsyncedPebble()
			stop()

			qg, stop = open()
			defer stop()
			require.False(t, qg.Runtime().NeedsCatchup(), "recovery deleted the state of the group")
			for pid, n := range want {
				require.Equal(t, uint64(n), uint64(qg.partition(pid).qv2.AppliedSeq()), "partition %d", pid)
			}
		})
	}
}

// TestKVGroupCrashAfterIdlePartitionCheckpoint does the same with a KV group,
// which saves one LSN for all of its partitions.
func TestKVGroupCrashAfterIdlePartitionCheckpoint(t *testing.T) {
	const (
		a = partition.PartitionID(84)
		b = partition.PartitionID(85)
	)
	for _, frozen := range []bool{false, true} {
		t.Run(fmt.Sprintf("frozen=%v", frozen), func(t *testing.T) {
			ctx := t.Context()
			d := newIdleCkptDisk(t, 5200, pebblepool.ClassKV)
			open := func() (*KVGroup, func()) {
				wc, db, closeDisk := d.open()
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
				return g, func() {
					_ = g.Close()
					closeDisk()
				}
			}
			g, stop := open()
			for _, pid := range []partition.PartitionID{a, b} {
				g.meta.RecordCPKnownEpoch(pid, 1)
				require.NoError(t, g.InitPartition(ctx, pid, 1))
				g.meta.RecordCPActivatedEpoch(pid, 1)
				_, err := g.ensurePartition(ctx, pid, 1, true, 1)
				require.NoError(t, err)
			}
			keys := map[partition.PartitionID][]kvstore.Key{}
			set := func(pid partition.PartitionID, n int) {
				for range n {
					k := kvTestKey(t, kvstore.KindValue, fmt.Sprintf("p%d", pid), fmt.Sprintf("k-%d", len(keys[pid])))
					_, err := g.partition(pid).tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("v")})
					require.NoError(t, err)
					keys[pid] = append(keys[pid], k)
				}
			}

			set(a, 3)
			reclaimAndSave(t, g.ReclaimWALContext, g.walCoord, ctx)
			set(b, 5)
			if frozen {
				_, err := g.FreezePartition(ctx, PartFreezeReq{PartitionID: a, ExpectedEpoch: 1})
				require.NoError(t, err)
			}
			_, err := g.AppendTermBarrier(2)
			require.NoError(t, err)
			require.NoError(t, g.PersistAndApplyCommitted())
			reclaimAndSave(t, g.ReclaimWALContext, g.walCoord, ctx)
			require.Greater(t, g.wal.Checkpoint(1), uint64(10), "the WAL floor is past the records of a")
			if frozen {
				_, err := g.UnfreezePartition(ctx, PartUnfreezeReq{PartitionID: a, ExpectedEpoch: 1, NewEpoch: 2})
				require.NoError(t, err)
				g.meta.RecordCPKnownEpoch(a, 2)
				p := g.partition(a)
				p.Mu.Lock()
				p.CPActivatedEpoch = 2
				p.Mu.Unlock()
			}
			set(a, 1)
			require.NoError(t, g.PersistAndApplyCommitted())
			_, err = g.flushDBContext(ctx)
			require.NoError(t, err)
			set(a, 1)
			d.loseUnsyncedPebble()
			stop()

			g, stop = open()
			defer stop()
			require.False(t, g.NeedsCatchup(), "recovery deleted the state of the group")
			for pid, ks := range keys {
				for _, k := range ks {
					_, v, err := g.partition(pid).tbl.Get(ctx, k, nil)
					require.NoError(t, err)
					require.Equal(t, []byte("v"), v)
				}
			}
		})
	}
}

package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	ckptGapA = partition.PartitionID(uint64(DefaultQueuePartitionIDBase) + 1)
	ckptGapB = partition.PartitionID(uint64(DefaultQueuePartitionIDBase) + 2)
)

// ckptGapRig runs one queue group on a disk that can lose power.
type ckptGapRig struct {
	t    *testing.T
	disk *idleCkptDisk
	wc   *wal.NodeWALCoordinator
	db   *pebblepool.DB
	qg   *QueueGroup
	// closeDisk closes the WAL and pebble, but not the group.
	closeDisk func()
	pids      []partition.PartitionID
	want      map[partition.PartitionID]int
	// sidecarErr fails each write of qgroup_ckpt.bin.  sidecarWrites counts them.
	sidecarErr    atomic.Pointer[error]
	sidecarWrites atomic.Int64
}

type ckptGapFS struct {
	sys.FileStore
	rig *ckptGapRig
}

func (f *ckptGapFS) Open(name string) (sys.File, error) {
	if strings.HasPrefix(name, "qgroup_ckpt.") && strings.HasSuffix(name, ".tmp") {
		f.rig.sidecarWrites.Add(1)
		if err := f.rig.sidecarErr.Load(); err != nil {
			return nil, *err
		}
	}
	return f.FileStore.Open(name)
}

func newCkptGapRig(t *testing.T, pids ...partition.PartitionID) *ckptGapRig {
	r := &ckptGapRig{
		t:    t,
		disk: newIdleCkptDisk(t, 5300, pebblepool.ClassQueue),
		want: map[partition.PartitionID]int{},
	}
	coldFS := r.disk.coldFS
	r.disk.coldFS = func(pid partition.PartitionID) (sys.FileStore, error) {
		fs, err := coldFS(pid)
		if err != nil {
			return nil, err
		}
		return &ckptGapFS{FileStore: fs, rig: r}, nil
	}
	r.openDisk()
	require.NoError(t, r.openGroup())
	for _, pid := range pids {
		r.qg.meta.RecordCPKnownEpoch(pid, 1)
		require.NoError(t, r.qg.InitPartition(t.Context(), pid, 1))
	}
	r.pids = pids
	r.activate()
	return r
}

func (r *ckptGapRig) openDisk() {
	r.wc, r.db, r.closeDisk = r.disk.open()
}

func (r *ckptGapRig) openGroup() error {
	qg, err := OpenQueueGroup(QueueGroupConfig{
		GroupID:              1,
		NodeID:               "n1",
		WALCoord:             r.wc,
		PebbleDB:             r.db,
		PebbleFS:             r.disk.pebble,
		Clock:                r.disk.clk,
		InitialRole:          queueengine.RolePrimary,
		ColdLogFSFactory:     r.disk.coldFS,
		ColdLogRemoveFS:      r.disk.removeFS,
		ColdLogDisableAdvise: true,
	})
	if err == nil {
		r.qg = qg
	}
	return err
}

func (r *ckptGapRig) activate() {
	for _, pid := range r.pids {
		r.qg.meta.RecordCPKnownEpoch(pid, 1)
		r.qg.meta.RecordCPActivatedEpoch(pid, 1)
		p := r.qg.partition(pid)
		p.Mu.Lock()
		p.CPActivatedEpoch = 1
		p.Mu.Unlock()
	}
}

func (r *ckptGapRig) enqueue(pid partition.PartitionID, n int) {
	r.t.Helper()
	for range n {
		_, err := r.qg.Enqueue(r.t.Context(), pid, 1, stqueue.EnqueueReq{
			Pointer: makeQueuePointerForGroup(makeQueueV2Scope16(0xCA48, uint64(pid-ckptGapA+1)), 1, uint64(pid-ckptGapA+1)),
			ItemID:  fmt.Appendf(nil, "job-%d-%d", pid, r.want[pid]),
			AtMS:    r.disk.clk.Now().UnixMilli(),
		})
		require.NoError(r.t, err)
		r.want[pid]++
	}
	require.NoError(r.t, r.qg.FlushPendingReplicated())
}

func (r *ckptGapRig) flushPebble() {
	r.t.Helper()
	_, err := r.qg.flushDBContext(r.t.Context())
	require.NoError(r.t, err)
}

func (r *ckptGapRig) checkpoint() {
	r.t.Helper()
	reclaimAndSave(r.t, r.qg.ReclaimWALContext, r.wc, r.t.Context())
}

func (r *ckptGapRig) savedFloor() uint64 { return r.qg.wal.Checkpoint(1) }

// powerLoss keeps only the pebble data that is on disk now.  release runs
// before the old group closes.
func (r *ckptGapRig) powerLoss(release func()) {
	r.t.Helper()
	r.disk.loseUnsyncedPebble()
	if release != nil {
		release()
	}
	_ = r.qg.Close()
	r.closeDisk()
	r.openDisk()
}

func (r *ckptGapRig) stop() {
	_ = r.qg.Close()
	r.closeDisk()
}

func (r *ckptGapRig) check() {
	r.t.Helper()
	require.False(r.t, r.qg.Runtime().NeedsCatchup(), "recovery deleted the state of the group")
	for pid, n := range r.want {
		require.Equal(r.t, uint64(n), uint64(r.qg.partition(pid).qv2.AppliedSeq()), "partition %d", pid)
	}
}

// commitWithoutApply commits a control record while the apply loop is stopped.
// the record is in the memory state of the partition but not in the engine.
func (r *ckptGapRig) commitWithoutApply(epoch partition.OwnershipEpoch, op partControlOp, inMemory func(*queueGroupPartition) bool) (release func()) {
	r.t.Helper()
	p := r.qg.partition(ckptGapA)
	r.qg.rt.PauseAndDrainApply()
	ctx, cancel := context.WithCancel(r.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = r.qg.stageAndCommitControlOp(ctx, ckptGapA, epoch, p.currentLastSeq(), op)
	}()
	require.Eventually(r.t, func() bool {
		p.Mu.RLock()
		defer p.Mu.RUnlock()
		return inMemory(p)
	}, 5*time.Second, time.Millisecond)
	return func() {
		cancel()
		// Close before resuming apply so abrupt power loss never applies the
		// paused control op after loseUnsyncedPebble() captured disk state.
		_ = r.qg.Close()
		r.qg.rt.ResumeApply()
		<-done
	}
}

// TestQueueGroupCheckpointWithUnsavedRecord checkpoints the group while
// partition a cannot save its last record.  the WAL floor must move up to that
// record, and recovery must accept that floor.
func TestQueueGroupCheckpointWithUnsavedRecord(t *testing.T) {
	for _, tc := range []struct {
		name string
		// start returns a function that ends the state.
		start func(r *ckptGapRig) func()
		// deleted is true when the log deletes partition a, which then does not
		// stop the WAL floor.
		deleted bool
	}{
		{
			name: "freeze waits for a write",
			start: func(r *ckptGapRig) func() {
				p := r.qg.partition(ckptGapA)
				part, err := r.qg.preparePrimaryWrite(r.t.Context(), ckptGapA, 1)
				require.NoError(r.t, err)
				ctx, cancel := context.WithCancel(r.t.Context())
				done := make(chan struct{})
				go func() {
					defer close(done)
					_, _ = r.qg.FreezePartition(ctx, PartFreezeReq{
						PartitionID:   ckptGapA,
						ExpectedEpoch: 1,
					})
				}()
				require.Eventually(r.t, func() bool {
					p.Mu.RLock()
					defer p.Mu.RUnlock()
					return p.FreezeFencing
				}, 5*time.Second, time.Millisecond)
				return func() {
					cancel()
					<-done
					part.EndWrite()
				}
			},
		},
		{
			name: "freeze is committed but not applied",
			start: func(r *ckptGapRig) func() {
				return r.commitWithoutApply(1, partControlOp{
					Op:          partOpFreeze,
					FrozenEpoch: 1,
					FrozenAtSeq: r.qg.partition(ckptGapA).currentLastSeq(),
				}, func(p *queueGroupPartition) bool { return p.Frozen })
			},
		},
		{
			name: "reclaim is committed but not applied",
			start: func(r *ckptGapRig) func() {
				return r.commitWithoutApply(2, partControlOp{
					Op:                partOpReclaim,
					ReclaimBelowEpoch: 2,
				}, func(p *queueGroupPartition) bool { return p.Reclaimed })
			},
			deleted: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCkptGapRig(t, ckptGapA, ckptGapB)
			r.enqueue(ckptGapA, 3)
			r.checkpoint()
			r.enqueue(ckptGapB, 5)
			r.enqueue(ckptGapA, 1)
			unsaved := r.qg.AppliedGroupLSN.Load()
			release := tc.start(r)
			r.checkpoint()
			if tc.deleted {
				require.Equal(t, unsaved+1, r.savedFloor())
			} else {
				require.Equal(t, unsaved, r.savedFloor(), "only the unsaved record of a can stop the WAL floor")
			}
			r.flushPebble()
			r.powerLoss(release)
			require.NoError(t, r.openGroup())
			defer r.stop()
			require.False(t, r.qg.Runtime().NeedsCatchup(), "recovery deleted the state of the group")
			require.Equal(t, uint64(5), uint64(r.qg.partition(ckptGapB).qv2.AppliedSeq()))
			if tc.deleted {
				require.Nil(t, r.qg.partition(ckptGapA))
			} else {
				require.Equal(t, uint64(4), uint64(r.qg.partition(ckptGapA).qv2.AppliedSeq()))
			}
		})
	}
}

// TestQueueGroupCheckpointWithStagedPartition checkpoints a follower that has the
// staged files of a move but not the record that installs them.  the staged
// partition must not stop the WAL floor, before or after a power loss.
func TestQueueGroupCheckpointWithStagedPartition(t *testing.T) {
	src := newCkptGapRig(t, ckptGapA)
	defer src.stop()
	src.enqueue(ckptGapA, 3)
	src.checkpoint()
	snap, err := src.qg.ReadPartitionSnapshotChunk(t.Context(), PartSnapReadReq{
		PartitionID:    ckptGapA,
		OwnershipEpoch: 1,
	})
	require.NoError(t, err)
	require.True(t, snap.Done)

	r := newCkptGapRig(t, ckptGapB)
	r.enqueue(ckptGapB, 3)
	_, err = r.qg.StagePartitionSnapshotChunk(t.Context(), PartSnapInstallReq{
		PartitionID:   ckptGapA,
		ExpectedEpoch: 2,
		TargetGen:     1,
		SnapID:        snap.SnapID,
		SnapSeq:       snap.SnapSeq,
		Entries:       snap.Entries,
		Final:         true,
	})
	require.NoError(t, err)
	require.NotNil(t, r.qg.partition(ckptGapA))
	require.Zero(t, r.qg.partition(ckptGapA).lastWrittenCkptLSN)
	for range 2 {
		r.enqueue(ckptGapB, 3)
		r.checkpoint()
		require.Equal(t, r.qg.AppliedGroupLSN.Load()+1, r.savedFloor())
		r.enqueue(ckptGapB, 1)
		r.flushPebble()
		r.powerLoss(nil)
		require.NoError(t, r.openGroup())
		r.activate()
		r.check()
	}
	r.stop()
}

// TestQueueGroupFirstWALFloorAfterOpen saves the WAL floor that an open sets.
// then partition a applies one more record, pebble flushes it, and the power
// fails before the first checkpoint.
func TestQueueGroupFirstWALFloorAfterOpen(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reopen func(r *ckptGapRig)
	}{
		{
			name: "no floor was saved",
			reopen: func(r *ckptGapRig) {
				r.flushPebble()
				r.powerLoss(nil)
			},
		},
		{
			name: "no checkpoint file of a partition",
			reopen: func(r *ckptGapRig) {
				r.checkpoint()
				fs := r.qg.partition(ckptGapA).partFS
				require.NoError(r.t, fs.Remove(qGroupCkptMetaFileName))
				require.NoError(r.t, fs.SyncDir())
				r.powerLoss(nil)
			},
		},
		{
			name: "same process and pebble is not flushed",
			reopen: func(r *ckptGapRig) {
				_ = r.qg.Close()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCkptGapRig(t, ckptGapA, ckptGapB)
			tc.reopen(r)
			require.NoError(t, r.openGroup())
			r.check()
			r.activate()
			require.NoError(t, r.wc.PersistCheckpoints())
			require.NotZero(t, r.savedFloor())
			if tc.name != "same process and pebble is not flushed" {
				r.enqueue(ckptGapA, 1)
				r.flushPebble()
			}
			r.powerLoss(nil)
			require.NoError(t, r.openGroup())
			defer r.stop()
			r.check()
		})
	}
}

// TestQueueGroupOpenWithFullDisk opens a group that must save checkpoint files
// while the disk is full.  the open fails and deletes nothing.
func TestQueueGroupOpenWithFullDisk(t *testing.T) {
	r := newCkptGapRig(t, ckptGapA, ckptGapB)
	r.flushPebble()
	r.powerLoss(nil)
	var full error = syscall.ENOSPC
	r.sidecarErr.Store(&full)
	for range 3 {
		require.ErrorIs(t, r.openGroup(), syscall.ENOSPC)
	}
	require.NoError(t, r.wc.PersistCheckpoints())
	r.sidecarErr.Store(nil)
	require.NoError(t, r.openGroup())
	r.activate()
	r.enqueue(ckptGapA, 2)
	r.checkpoint()

	// each checkpoint file is current, so this open does not write one.
	r.powerLoss(nil)
	r.sidecarErr.Store(&full)
	r.sidecarWrites.Store(0)
	require.NoError(t, r.openGroup())
	defer r.stop()
	require.Zero(t, r.sidecarWrites.Load())
	r.check()
}

type qMemSnapFaultFS struct {
	sys.FileStore
	errPtr *atomic.Pointer[error]
}

func (f *qMemSnapFaultFS) Open(name string) (sys.File, error) {
	if strings.HasPrefix(name, qGroupMemSnapTmpName) {
		if ep := f.errPtr.Load(); ep != nil && *ep != nil {
			return nil, *ep
		}
	}
	return f.FileStore.Open(name)
}

// TestOpenQueueGroupWithNilWAL verifies P0-1: opening and reopening a
// QueueGroup with WALCoord == nil and WAL == nil must never panic in
// reopenAllPartitionsFromDB.
func TestOpenQueueGroupWithNilWAL(t *testing.T) {
	ctx := t.Context()
	clk := newOffsetWallClock()
	mp, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
	require.NoError(t, err)
	defer func() { _ = mp.Close() }()

	coldFSs := map[partition.PartitionID]*sim.SimFS{}
	coldFSFactory := func(pid partition.PartitionID) (sys.FileStore, error) {
		fs := coldFSs[pid]
		if fs == nil {
			fs = sim.NewSimFS(sim.NewRand(5500 + uint64(pid)))
			coldFSs[pid] = fs
		}
		return fs, nil
	}

	openGroup := func() *QueueGroup {
		g, err := OpenQueueGroup(QueueGroupConfig{
			GroupID:              1,
			NodeID:               "n1",
			MemDB:                mp.DBForGroup(1),
			Clock:                clk,
			InitialRole:          queueengine.RolePrimary,
			ColdLogFSFactory:     coldFSFactory,
			ColdLogDisableAdvise: true,
		})
		require.NoError(t, err)
		return g
	}

	g := openGroup()
	g.meta.RecordCPKnownEpoch(ckptGapA, 1)
	require.NoError(t, g.InitPartition(ctx, ckptGapA, 1))
	g.meta.RecordCPActivatedEpoch(ckptGapA, 1)
	p := g.partition(ckptGapA)
	require.NotNil(t, p)
	p.Mu.Lock()
	p.CPActivatedEpoch = 1
	p.Mu.Unlock()

	_, err = g.Enqueue(ctx, ckptGapA, 1, stqueue.EnqueueReq{
		Pointer: makeQueuePointerForGroup(makeQueueV2Scope16(0xCA50, 1), 1, 1),
		ItemID:  []byte("nil-wal-job"),
		AtMS:    clk.Now().UnixMilli(),
	})
	require.NoError(t, err)
	require.NoError(t, g.FlushPendingReplicated())
	_, err = g.Checkpoint(ctx)
	require.NoError(t, err)
	require.NoError(t, g.Close())

	// Reopen with nil WAL: must succeed without panic and preserve partition data.
	g = openGroup()
	defer func() { _ = g.Close() }()
	require.NotNil(t, g.partition(ckptGapA))
	require.Equal(t, uint64(1), uint64(g.partition(ckptGapA).qv2.AppliedSeq()))
}

// TestQueueGroupMemPoolFirstWALFloorAfterReopen verifies P1-2 (A16 Part 1 for
// QueueGroup): closing and reopening a MemPool-backed QueueGroup in the same
// process while wal.ckpt == 0 must flush MemDB (and persist queuegroup.memsnap
// when MetaFS is configured, failing closed on ENOSPC) before recovery publishes
// effectiveGroupLSN+1 as the WAL checkpoint floor, so power loss cannot wipe
// the group.
func TestQueueGroupMemPoolFirstWALFloorAfterReopen(t *testing.T) {
	const groupID = uint32(1)
	for _, tc := range []struct {
		name       string
		useMetaFS  bool
		testENOSPC bool
	}{
		{name: "with_metaFS_power_loss_fresh_mempool", useMetaFS: true},
		{name: "without_metaFS_memdb_crash", useMetaFS: false},
		{name: "with_metaFS_enospc_fails_closed", useMetaFS: true, testENOSPC: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			clk := newOffsetWallClock()
			walFS := sim.NewSimFS(sim.NewRand(5510))
			var rawMetaFS *sim.SimFS
			var metaFS sys.FileStore
			var snapErr atomic.Pointer[error]
			if tc.useMetaFS {
				rawMetaFS = sim.NewSimFS(sim.NewRand(5511))
				metaFS = &qMemSnapFaultFS{FileStore: rawMetaFS, errPtr: &snapErr}
			}
			coldFSs := map[partition.PartitionID]*sim.SimFS{}
			coldFSFactory := func(pid partition.PartitionID) (sys.FileStore, error) {
				fs := coldFSs[pid]
				if fs == nil {
					fs = sim.NewSimFS(sim.NewRand(5520 + uint64(pid)))
					coldFSs[pid] = fs
				}
				return fs, nil
			}
			removeFS := func(pid partition.PartitionID) error {
				delete(coldFSs, pid)
				return nil
			}

			openWAL := func() (*wal.NodeWALCoordinator, func()) {
				w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				wc := wal.NewNodeWALCoordinator(w, clk)
				return wc, func() { _ = wc.Close() }
			}
			openPool := func() *pebblepool.MemPool {
				p, err := pebblepool.NewMemPool(pebblepool.ClassQueue, 1, 0, clk)
				require.NoError(t, err)
				return p
			}
			openGroup := func(wc *wal.NodeWALCoordinator, mp *pebblepool.MemPool) (*QueueGroup, error) {
				return OpenQueueGroup(QueueGroupConfig{
					GroupID:              groupID,
					NodeID:               "n1",
					Clock:                clk,
					WALCoord:             wc,
					MemDB:                mp.DBForGroup(groupID),
					MetaFS:               metaFS,
					InitialRole:          queueengine.RolePrimary,
					ColdLogFSFactory:     coldFSFactory,
					ColdLogRemoveFS:      removeFS,
					ColdLogDisableAdvise: true,
				})
			}

			wc, closeWAL := openWAL()
			mp := openPool()
			g, err := openGroup(wc, mp)
			require.NoError(t, err)

			g.meta.RecordCPKnownEpoch(ckptGapA, 1)
			require.NoError(t, g.InitPartition(ctx, ckptGapA, 1))
			g.meta.RecordCPActivatedEpoch(ckptGapA, 1)
			p := g.partition(ckptGapA)
			p.Mu.Lock()
			p.CPActivatedEpoch = 1
			p.Mu.Unlock()

			// Enqueue one job and checkpoint qv2 only (without saving wal.ckpt),
			// then close without flushing MemDB/memsnap (InitPartition + Enqueue
			// leave MemDB unflushed with wal.ckpt == 0).
			_, err = g.Enqueue(ctx, ckptGapA, 1, stqueue.EnqueueReq{
				Pointer: makeQueuePointerForGroup(makeQueueV2Scope16(0xCA51, 1), 1, 1),
				ItemID:  []byte("mempool-job"),
				AtMS:    clk.Now().UnixMilli(),
			})
			require.NoError(t, err)
			require.NoError(t, g.FlushPendingReplicated())
			_, err = p.qv2.Checkpoint(ctx)
			require.NoError(t, err)
			require.Zero(t, g.wal.Checkpoint(groupID), "no WAL floor is saved before the reopen")
			require.NoError(t, g.Close())

			if tc.testENOSPC {
				enospc := errors.Join(syscall.ENOSPC)
				snapErr.Store(&enospc)
				_, err = openGroup(wc, mp)
				require.ErrorIs(t, err, syscall.ENOSPC)
				require.NoError(t, wc.PersistCheckpoints())
				require.Zero(t, wc.WAL().Checkpoint(groupID), "failed reopen must not advance wal.ckpt")
				snapErr.Store(nil)
			}

			// Reopen in the same process on the shared MemPool while wal.ckpt == 0.
			g, err = openGroup(wc, mp)
			require.NoError(t, err)
			require.NoError(t, wc.PersistCheckpoints())
			require.Greater(t, g.wal.Checkpoint(groupID), uint64(1))
			require.NoError(t, g.Close())

			// Simulate abrupt power loss.
			closeWAL()
			walFS.Crash(sim.PowerLossDropAll)
			for _, fs := range coldFSs {
				fs.Crash(sim.PowerLossDropAll)
			}
			if tc.useMetaFS {
				rawMetaFS.Crash(sim.PowerLossDropAll)
				_ = mp.Close()
				mp = openPool() // fresh empty MemPool after reboot
			} else {
				require.NoError(t, mp.DBForGroup(groupID).Crash())
			}

			wc, closeWAL = openWAL()
			defer closeWAL()
			defer func() { _ = mp.Close() }()
			g, err = openGroup(wc, mp)
			require.NoError(t, err)
			defer func() { _ = g.Close() }()

			require.False(t, g.Runtime().NeedsCatchup(), "recovery deleted the state of the MemPool QueueGroup")
			require.NotNil(t, g.partition(ckptGapA))
			require.Equal(t, uint64(1), uint64(g.partition(ckptGapA).qv2.AppliedSeq()))
		})
	}
}

package cluster

import (
	"context"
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
	queuev2 "github.com/inngest/inngest/pkg/experimental/statestore/queue/v2"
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
		r.qg.recordCPKnownEpoch(pid, 1)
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
		InitialRole:          queuev2.RolePrimary,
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
		r.qg.recordCPKnownEpoch(pid, 1)
		r.qg.recordCPActivatedEpoch(pid, 1)
		p := r.qg.partition(pid)
		p.mu.Lock()
		p.cpActivatedEpoch = 1
		p.mu.Unlock()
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
func (r *ckptGapRig) commitWithoutApply(epoch partition.OwnershipEpoch, op qPartControlOp, inMemory func(*queueGroupPartition) bool) (release func()) {
	r.t.Helper()
	p := r.qg.partition(ckptGapA)
	r.qg.rt.PauseAndDrainApply()
	ctx, cancel := context.WithCancel(r.t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = r.qg.stageAndCommitControlOp(ctx, ckptGapA, epoch, p.currentLastSeq(), op)
	}()
	require.Eventually(r.t, func() bool {
		p.mu.RLock()
		defer p.mu.RUnlock()
		return inMemory(p)
	}, 5*time.Second, time.Millisecond)
	return func() {
		cancel()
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
					p.mu.RLock()
					defer p.mu.RUnlock()
					return p.freezeFencing
				}, 5*time.Second, time.Millisecond)
				return func() {
					cancel()
					<-done
					part.endWrite()
				}
			},
		},
		{
			name: "freeze is committed but not applied",
			start: func(r *ckptGapRig) func() {
				return r.commitWithoutApply(1, qPartControlOp{
					op:          qPartOpFreeze,
					frozenEpoch: 1,
					frozenAtSeq: r.qg.partition(ckptGapA).currentLastSeq(),
				}, func(p *queueGroupPartition) bool { return p.frozen })
			},
		},
		{
			name: "reclaim is committed but not applied",
			start: func(r *ckptGapRig) func() {
				return r.commitWithoutApply(2, qPartControlOp{
					op:                qPartOpReclaim,
					reclaimBelowEpoch: 2,
				}, func(p *queueGroupPartition) bool { return p.reclaimed })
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
			unsaved := r.qg.appliedGroupLSN.Load()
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
		require.Equal(t, r.qg.appliedGroupLSN.Load()+1, r.savedFloor())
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

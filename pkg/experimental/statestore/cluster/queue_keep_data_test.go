package cluster

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
)

const (
	keepPartA = partition.PartitionID(uint64(DefaultQueuePartitionIDBase) + 1)
	keepPartB = partition.PartitionID(uint64(DefaultQueuePartitionIDBase) + 2)
)

// stepFS stops the process at one write to the directory of the group.
type stepFS struct {
	*sim.SimFS
	steps   int
	stopAt  int
	stopped chan struct{}
}

func (f *stepFS) step() {
	f.steps++
	if f.steps == f.stopAt {
		// A dead process does not run its deferred calls.
		close(f.stopped)
		select {}
	}
}

func (f *stepFS) Open(name string) (sys.File, error) {
	file, err := f.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &stepFile{File: file, fs: f}, nil
}

func (f *stepFS) Remove(name string) error {
	f.step()
	return f.SimFS.Remove(name)
}

func (f *stepFS) Rename(from, to string) error {
	f.step()
	return f.SimFS.Rename(from, to)
}

func (f *stepFS) SyncDir() error {
	f.step()
	return f.SimFS.SyncDir()
}

type stepFile struct {
	sys.File
	fs *stepFS
}

func (f *stepFile) Pwrite(p []byte, off int64) (int, error) {
	f.fs.step()
	return f.File.Pwrite(p, off)
}

func (f *stepFile) Fdatasync() error {
	f.fs.step()
	return f.File.Fdatasync()
}

// keepRig is one replica of a queue group and its disk.
type keepRig struct {
	t    *testing.T
	d    *idleCkptDisk
	meta *stepFS
	qg   *QueueGroup
	stop func()
	n    int
}

func newKeepRig(t *testing.T, seed uint64) *keepRig {
	return &keepRig{
		t:    t,
		d:    newIdleCkptDisk(t, seed, pebblepool.ClassQueue),
		meta: &stepFS{SimFS: sim.NewSimFS(sim.NewRand(seed + 1))},
	}
}

func (r *keepRig) tryOpen() error {
	wc, db, closeDisk := r.d.open()
	r.stop = closeDisk
	qg, err := OpenQueueGroup(QueueGroupConfig{
		GroupID:              1,
		NodeID:               "n1",
		WALCoord:             wc,
		PebbleDB:             db,
		PebbleFS:             r.d.pebble,
		Clock:                r.d.clk,
		InitialRole:          queueengine.RolePrimary,
		ColdLogFSFactory:     r.d.coldFS,
		ColdLogRemoveFS:      r.d.removeFS,
		ColdLogDisableAdvise: true,
		MetaFS:               r.meta,
	})
	if err != nil {
		return err
	}
	r.qg = qg
	r.stop = func() {
		_ = qg.Close()
		closeDisk()
	}
	return nil
}

func (r *keepRig) open() {
	r.t.Helper()
	require.NoError(r.t, r.tryOpen())
}

// losePower discards every write that is not synced and starts the process
// again.
func (r *keepRig) losePower() {
	r.t.Helper()
	r.d.loseUnsyncedPebble()
	r.stop()
	r.d.wal.Crash(sim.PowerLossDropAll)
	r.meta.Crash(sim.PowerLossDropAll)
	r.open()
}

// crashAt runs fn and loses power at the given write to the group directory.
// It reports false if fn made fewer writes.
func (r *keepRig) crashAt(step int, fn func()) (crashed bool) {
	stopped := make(chan struct{})
	r.meta = &stepFS{SimFS: r.meta.SimFS, stopAt: step, stopped: stopped}
	if r.qg != nil {
		r.qg.metaFS = r.meta
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
		r.meta.stopAt = 0
		return false
	case <-stopped:
		r.d.loseUnsyncedPebble()
		r.d.wal.Crash(sim.PowerLossDropAll)
		r.meta.Crash(sim.PowerLossDropAll)
		r.meta = &stepFS{SimFS: r.meta.SimFS}
		return true
	}
}

func (r *keepRig) enqueue(pid partition.PartitionID, n int) {
	r.t.Helper()
	for range n {
		_, err := r.qg.Enqueue(r.t.Context(), pid, 1, stqueue.EnqueueReq{
			Pointer: makeQueuePointerForGroup(makeQueueV2Scope16(0xCA48, uint64(pid-keepPartA+1)), 1, uint64(pid-keepPartA+1)),
			ItemID:  fmt.Appendf(nil, "job-%d", r.n),
			AtMS:    r.d.clk.Now().UnixMilli(),
		})
		require.NoError(r.t, err)
		r.n++
	}
	require.NoError(r.t, r.qg.FlushPendingReplicated())
}

// fill leaves records below the checkpoint, records above it that only the WAL
// has, and one partition that the checkpoint does not contain.
func (r *keepRig) fill(tail int) {
	r.t.Helper()
	r.open()
	for _, pid := range []partition.PartitionID{keepPartA, keepPartB} {
		r.qg.meta.RecordCPKnownEpoch(pid, 1)
		require.NoError(r.t, r.qg.InitPartition(r.t.Context(), pid, 1))
		r.qg.meta.RecordCPActivatedEpoch(pid, 1)
		p, err := r.qg.ensurePartition(r.t.Context(), pid, 1, true, 1)
		require.NoError(r.t, err)
		if p == nil {
			p = r.qg.partition(pid)
		}
		p.Mu.Lock()
		p.CPActivatedEpoch = 1
		p.Mu.Unlock()
	}
	r.enqueue(keepPartA, 4)
	reclaimAndSave(r.t, r.qg.ReclaimWALContext, r.qg.walCoord, r.t.Context())
	r.enqueue(keepPartB, tail)
	_, err := r.qg.flushDBContext(r.t.Context())
	require.NoError(r.t, err)
}

// loseWALPrefix moves the saved replay start past the checkpoint, so the next
// start finds a gap.
func (r *keepRig) loseWALPrefix(records uint64) {
	r.t.Helper()
	r.qg.walCoord.ResetShardCheckpoint(1, r.qg.rt.CheckpointLSN()+1+records)
	require.NoError(r.t, r.qg.walCoord.PersistCheckpoints())
}

func (r *keepRig) escalate() {
	_, _, _, err := r.qg.rt.Fence()
	require.NoError(r.t, err)
	ok, err := r.qg.EscalateStuckFenced()
	require.NoError(r.t, err)
	require.True(r.t, ok)
}

// diskData lists the partitions in Pebble with their checkpoint, and every cold
// file with its content.
func (r *keepRig) diskData() map[string]string {
	r.t.Helper()
	out := make(map[string]string)
	ents, err := r.qg.pebbleDB.ListPartitions(1)
	require.NoError(r.t, err)
	for _, ent := range ents {
		out[fmt.Sprintf("partition %d", ent.PartitionID)] = fmt.Sprint(ent.Meta.AppliedGroupLSN, ent.Meta.Incarnation)
	}
	for _, pid := range []partition.PartitionID{keepPartA, keepPartB} {
		fs, err := r.d.coldFS(pid)
		require.NoError(r.t, err)
		names, err := fs.List()
		require.NoError(r.t, err)
		for _, name := range names {
			f, err := fs.Open(name)
			require.NoError(r.t, err)
			size, err := f.Size()
			require.NoError(r.t, err)
			raw := make([]byte, size)
			if size > 0 {
				_, err = f.Pread(raw, 0)
				require.NoError(r.t, err)
			}
			require.NoError(r.t, f.Close())
			out[fmt.Sprintf("cold %d/%s", pid, name)] = string(raw)
		}
	}
	return out
}

func walHashes(t *testing.T, w *wal.WAL) map[uint64]uint64 {
	t.Helper()
	st, _ := w.ShardState(1)
	out := make(map[uint64]uint64)
	require.NoError(t, w.ReplayShardRange(1, 1, st.DurableLSN, func(rec wal.Record) error {
		out[rec.LSN] = rec.PrefixHash
		return nil
	}))
	return out
}

func (r *keepRig) copiedWAL() map[uint64]uint64 {
	r.t.Helper()
	names, err := r.meta.List()
	require.NoError(r.t, err)
	found := false
	for _, name := range names {
		found = found || name == "wal-00000001.seg"
	}
	if !found {
		return map[uint64]uint64{}
	}
	w, err := wal.Open(r.meta.SimFS, wal.WithClock(r.d.clk), wal.WithPerShardLSN(true))
	require.NoError(r.t, err)
	defer w.Close()
	return walHashes(r.t, w)
}

func (r *keepRig) requireKept(disk map[string]string, records map[uint64]uint64) {
	r.t.Helper()
	require.True(r.t, r.qg.NeedsCatchup())
	require.NotNil(r.t, r.qg.rt.KeptData(), "the replica does not report its data")
	require.Equal(r.t, disk, r.diskData(), "the replica lost local data")
	require.Equal(r.t, records, r.copiedWAL(), "the private WAL lost records")
}

func TestQueueKeepsDataAfterGapUntilInstall(t *testing.T) {
	r := newKeepRig(t, 9100)
	r.fill(6)
	r.loseWALPrefix(2)
	disk := r.diskData()
	records := walHashes(t, r.qg.wal)
	ckpt := r.qg.rt.CheckpointLSN()
	term := r.qg.rt.Term()
	st, _ := r.qg.wal.ShardState(1)

	for range 2 {
		r.losePower()
		r.requireKept(disk, records)
		kept := r.qg.rt.KeptData()
		require.Equal(t, ckpt, kept.CheckpointLSN)
		require.Equal(t, max(st.LastTerm, term), kept.LastTerm)
		require.Equal(t, uint64(len(records)), kept.DurableLSN-kept.FirstWALLSN+1)
		require.Len(t, kept.Partitions, 2)
		require.Empty(t, walHashes(t, r.qg.wal))
		require.False(t, r.qg.rt.WALRegistered(), "the shard still uses space in the shared WAL")
	}
	r.stop()
}

// The shard was healthy on disk, and only its place in the shared WAL was the
// problem.
func TestQueueKeepsDataAfterStuckFenceUntilInstall(t *testing.T) {
	r := newKeepRig(t, 9200)
	r.fill(6)
	disk := r.diskData()
	records := walHashes(t, r.qg.wal)
	r.escalate()
	for range 3 {
		r.requireKept(disk, records)
		r.losePower()
	}
	r.requireKept(disk, records)
	r.stop()
}

func TestQueueKeepDataCrashAtEachWrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(r *keepRig)
	}{
		{name: "gap at start", run: func(r *keepRig) { r.stop(); r.open() }},
		{name: "stuck fence", run: func(r *keepRig) { r.escalate() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			crashes := 0
			for step := 1; ; step++ {
				r := newKeepRig(t, 9300)
				r.fill(6)
				if tc.name == "gap at start" {
					r.loseWALPrefix(2)
				}
				disk := r.diskData()
				records := walHashes(t, r.qg.wal)
				if !r.crashAt(step, func() { tc.run(r) }) {
					r.stop()
					break
				}
				crashes++
				// A second loss of power at the same write of the repair.
				if r.crashAt(step, r.open) {
					r.open()
				}
				if !r.qg.NeedsCatchup() {
					// The marker was not on disk yet, so the start used the
					// intact files.
					require.Equal(t, "stuck fence", tc.name)
					require.Equal(t, records, walHashes(t, r.qg.wal))
				} else {
					r.requireKept(disk, records)
				}
				r.stop()
			}
			require.Greater(t, crashes, 8, "the crash points must cover the copy and kept.json")
		})
	}
}

func TestQueueKeepDataWhenCopyFails(t *testing.T) {
	t.Run("start fails and deletes nothing", func(t *testing.T) {
		r := newKeepRig(t, 9400)
		r.fill(6)
		r.loseWALPrefix(2)
		disk := r.diskData()
		records := walHashes(t, r.qg.wal)
		r.stop()
		r.meta.SetCapacityLimit(64)
		require.Error(t, r.tryOpen())
		r.stop()
		r.meta.SetCapacityLimit(0)
		r.open()
		r.requireKept(disk, records)
		r.stop()
	})
	t.Run("stuck fence still releases the shared WAL", func(t *testing.T) {
		r := newKeepRig(t, 9500)
		r.fill(6)
		disk := r.diskData()
		// Allow install.inprogress (4096 bytes) to succeed while the private
		// WAL copy (segment header + records > 512 bytes) hits ENOSPC.
		r.meta.SetCapacityLimit(4096 + 512)
		r.escalate()
		require.False(t, r.qg.rt.WALRegistered())
		require.Nil(t, r.qg.rt.KeptData())
		names, err := r.meta.List()
		require.NoError(t, err)
		require.NotContains(t, names, "wal-00000001.seg", "a partial copy uses space on a full disk")
		r.meta.SetCapacityLimit(0)
		r.losePower()
		require.NotNil(t, r.qg.rt.KeptData())
		require.Equal(t, disk, r.diskData())
		r.stop()
	})
}

func TestQueueKeptFilesIgnoreTableSync(t *testing.T) {
	r := newKeepRig(t, 9600)
	r.fill(6)
	r.loseWALPrefix(2)
	disk := r.diskData()
	r.losePower()
	require.NoError(t, r.qg.SyncPartitionsFromTable(&Table{
		Version: 1,
		Shards:  map[uint32]ShardRow{1: {ShardID: 1, Kind: ShardKindQueue}},
	}))
	require.Empty(t, r.qg.sortedPartitionsSnapshot())
	require.Equal(t, disk, r.diskData())
	r.stop()
}

// install copies the snapshot of src into dst. It stops after the wipe if
// finish is false.
func (r *keepRig) install(src *keepRig, finish bool) {
	r.t.Helper()
	_, d, _, hash := src.qg.rt.WALState()
	pin, lsn, files, unpin, err := src.qg.PinSnapshotWithHandle(d)
	require.NoError(r.t, err)
	defer unpin()
	require.Equal(r.t, d, lsn)
	require.NoError(r.t, r.qg.WipeForInstall())
	if !finish {
		return
	}
	for _, f := range files {
		buf := make([]byte, f.Size)
		for off := int64(0); off < f.Size; {
			n, rerr := src.qg.ReadSnapshotChunkForPin(pin, f.Family, f.Name, off, buf[off:])
			if !errors.Is(rerr, io.EOF) {
				require.NoError(r.t, rerr)
			}
			require.Positive(r.t, n)
			off += int64(n)
		}
		require.NoError(r.t, r.qg.WriteSnapshotChunk(f.Family, f.Name, 0, buf))
		require.NoError(r.t, r.qg.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
	}
	require.NoError(r.t, r.qg.ResetFromSnapshot(src.qg.rt.Term(), lsn, hash))
}

func TestQueueInstallReplacesKeptData(t *testing.T) {
	src := newKeepRig(t, 9700)
	src.fill(6)
	defer src.stop()
	want := src.qg.partition(keepPartB).qv2.AppliedSeq()

	crashes := 0
	for step := 1; ; step++ {
		r := newKeepRig(t, 9710)
		r.fill(6)
		r.loseWALPrefix(2)
		disk := r.diskData()
		records := walHashes(t, r.qg.wal)
		r.losePower()
		r.requireKept(disk, records)

		if r.crashAt(step, func() { r.install(src, true) }) {
			crashes++
			r.open()
			started, err := installmarker.HasNamed(r.meta, "wipe.started")
			require.NoError(t, err)
			if kept := r.qg.rt.KeptData(); kept != nil {
				require.False(t, started, "an install can have deleted files, but the replica reports kept data")
				if !maps.Equal(disk, r.diskData()) {
					// The install completed and only the marker was left.
					require.Equal(t, r.qg.rt.KeptData().CheckpointLSN, src.qg.rt.DurableLSN())
				}
			} else {
				// If wipe.started was written and crashed before removeKept,
				// recovery must have cleaned up orphaned kept.json and wal-*.
				names, lErr := r.meta.List()
				require.NoError(t, lErr)
				require.NotContains(t, names, "kept.json")
				require.NotContains(t, names, "wal-00000001.seg")
			}
			if r.qg.NeedsCatchup() {
				r.install(src, true)
			}
		}
		require.False(t, r.qg.NeedsCatchup())
		require.Nil(t, r.qg.rt.KeptData())
		require.Equal(t, want, r.qg.partition(keepPartB).qv2.AppliedSeq())
		names, err := r.meta.List()
		require.NoError(t, err)
		for _, name := range []string{"kept.json", "wipe.started", "install.inprogress", "wal-00000001.seg"} {
			require.NotContains(t, names, name)
		}
		r.losePower()
		require.False(t, r.qg.NeedsCatchup(), "an installed replica needs a second install after a restart")
		require.Equal(t, want, r.qg.partition(keepPartB).qv2.AppliedSeq())
		r.stop()
		if step > crashes {
			break
		}
	}
	require.Greater(t, crashes, 4)
}

func TestQueueRestartDeletesPartialInstall(t *testing.T) {
	src := newKeepRig(t, 9800)
	src.fill(6)
	defer src.stop()
	r := newKeepRig(t, 9810)
	r.fill(6)
	r.loseWALPrefix(2)
	r.losePower()
	r.install(src, false)
	r.losePower()
	require.True(t, r.qg.NeedsCatchup())
	require.Nil(t, r.qg.rt.KeptData(), "partial files are not a source for recovery")
	r.stop()
}

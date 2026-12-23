package cluster

import (
	"bytes"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// blockingSyncFS stops every Fdatasync on its files while armed.  the test
// uses it to keep a WAL append between the write and the durable point.
type blockingSyncFS struct {
	*sim.SimFS
	armed   atomic.Bool
	mu      sync.Mutex
	entered chan struct{}
	release chan struct{}
}

func newBlockingSyncFS(inner *sim.SimFS) *blockingSyncFS {
	return &blockingSyncFS{
		SimFS: inner,
	}
}

func (b *blockingSyncFS) arm() (entered <-chan struct{}, release func()) {
	b.mu.Lock()
	b.entered = make(chan struct{})
	b.release = make(chan struct{})
	en, rel := b.entered, b.release
	b.mu.Unlock()
	b.armed.Store(true)
	var once sync.Once
	return en, func() {
		once.Do(func() {
			b.armed.Store(false)
			close(rel)
		})
	}
}

func (b *blockingSyncFS) Open(name string) (sys.File, error) {
	f, err := b.SimFS.Open(name)
	if err != nil {
		return nil, err
	}
	return &blockingSyncFile{
		File: f,
		fs:   b,
	}, nil
}

type blockingSyncFile struct {
	sys.File
	fs *blockingSyncFS
}

func (f *blockingSyncFile) Fdatasync() error {
	if f.fs.armed.Load() {
		f.fs.mu.Lock()
		en, rel := f.fs.entered, f.fs.release
		f.fs.mu.Unlock()
		select {
		case <-en:
		default:
			close(en)
		}
		<-rel
	}
	return f.File.Fdatasync()
}

// TestFollowerCloseBetweenAppendAndApplyDoesNotDiverge closes a queue
// follower while a replicated record is in the WAL and not yet applied.  the
// close must not set the follower divergence flag, and after reopen the
// record must be in the WAL and apply when the primary commits it.
func TestFollowerCloseBetweenAppendAndApplyDoesNotDiverge(t *testing.T) {
	const sid uint32 = 171
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := newBlockingSyncFS(sim.NewSimFS(sim.NewRand(17101)))
	pebbleVFS := vfs.NewMem()
	partColdFS := make(map[partition.PartitionID]*sim.SimFS)

	open := func() (*QueueGroup, *wal.WAL, *wal.NodeWALCoordinator, *pebblepool.Pool) {
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		wc := wal.NewNodeWALCoordinator(w, clk)
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:    "pebble",
			FS:     pebbleVFS,
			NumDBs: 1,
			Class:  pebblepool.ClassQueue,
		})
		require.NoError(t, err)
		qs, err := OpenQueueGroup(QueueGroupConfig{
			GroupID:          sid,
			Clock:            clk,
			WAL:              w,
			WALCoord:         wc,
			PebbleDB:         pool.DBForGroup(sid),
			PebbleFS:         pebbleVFS,
			SnapshotDir:      "pebble-snap",
			StartFenced:      true,
			CommitTracking:   true,
			DeferEngineApply: true,
			OverlayBytes:     2 << 20,
			ColdLogFSFactory: func(pid partition.PartitionID) (sys.FileStore, error) {
				if fs, ok := partColdFS[pid]; ok {
					return fs, nil
				}
				fs := sim.NewSimFS(sim.NewRand(17102 + uint64(pid)))
				partColdFS[pid] = fs
				return fs, nil
			},
		})
		require.NoError(t, err)
		require.NoError(t, syncTestDefaultQueuePartition(qs))
		qs.UnfenceFollower(1)
		return qs, w, wc, pool
	}

	ptr := queueTestPtr(7, 71, 701)
	nowMS := clk.NowMS()
	body := bytes.Repeat([]byte("c"), 128)
	var recs []wal.Record
	var prevHash uint64
	for lsn := uint64(1); lsn <= 3; lsn++ {
		r := queueTestEnqueueRecord(sid, 1, lsn, prevHash, ptr,
			fmt.Sprintf("close-apply-%d", lsn), queueTestGroupID(lsn),
			nowMS+int64(lsn), nowMS, body)
		prevHash = r.PrefixHash
		recs = append(recs, r)
	}

	qs, w, wc, pool := open()
	f := NewFollower(sid, qs, clk)
	f.SetWAL(w)

	ack := f.HandleBatch(ReplBatchMsg{
		ShardID:            sid,
		Epoch:              1,
		Term:               1,
		LeaderCommittedLSN: 2,
		Records:            recs[:2],
	})
	require.True(t, ack.OK, "base batch: %s", ack.ErrMsg)
	require.NoError(t, qs.FlushPendingReplicated())
	require.Equal(t, uint64(2), qs.AppliedLSN())

	// record 3 is appended with commit 2, so it stays unapplied.  the WAL
	// fsync blocks until the shard close has started.
	entered, release := walFS.arm()
	defer release()
	ackCh := make(chan ReplAckMsg, 1)
	go func() {
		ackCh <- f.HandleBatch(ReplBatchMsg{
			ShardID:            sid,
			Epoch:              1,
			Term:               1,
			PrevLSN:            2,
			PrevPrefixHash:     recs[1].PrefixHash,
			LeaderCommittedLSN: 2,
			Records:            recs[2:3],
		})
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("WAL fsync for record 3 did not start")
	}

	closeErr := make(chan error, 1)
	go func() {
		closeErr <- qs.Close()
	}()
	queueWaitUntil(t, 10*time.Second, nil, qs.IsFenced, "shard close starts")
	release()

	var ack3 ReplAckMsg
	select {
	case ack3 = <-ackCh:
	case <-time.After(10 * time.Second):
		t.Fatal("HandleBatch for record 3 did not return")
	}
	select {
	case err := <-closeErr:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("QueueGroup.Close did not return")
	}

	require.False(t, ack3.OK)
	require.Contains(t, ack3.ErrMsg, stqueue.ErrClosed.Error())
	require.False(t, ack3.NeedCatchup, "a clean close must not ask for catch-up")
	require.False(t, f.ApplyDiverged(), "a clean close must not set the divergence flag")
	require.False(t, f.NeedsCatchup(), "a clean close must not set needs catch-up")
	require.NoError(t, wc.Close())
	require.NoError(t, pool.Close())

	qs2, w2, wc2, pool2 := open()
	t.Cleanup(func() {
		_ = qs2.Close()
		_ = wc2.Close()
		_ = pool2.Close()
	})
	_, dur, _, hash := qs2.WALState()
	require.Equal(t, uint64(3), dur, "record 3 must be in the WAL after reopen")
	require.Equal(t, recs[2].PrefixHash, hash)
	require.NoError(t, qs2.UnhealthyError())

	f2 := NewFollower(sid, qs2, clk)
	f2.SetWAL(w2)
	hb := f2.HandleBatch(ReplBatchMsg{
		ShardID:            sid,
		Epoch:              1,
		Term:               1,
		PrevLSN:            3,
		PrevPrefixHash:     recs[2].PrefixHash,
		LeaderCommittedLSN: 3,
	})
	require.True(t, hb.OK, "commit heartbeat after reopen: %s", hb.ErrMsg)
	require.NoError(t, w2.PersistCommittedLSN(sid, 3))
	queueWaitUntil(t, 10*time.Second, func() {
		clk.Advance(5 * time.Millisecond)
		qs2.NotifyPersistedCommit()
	}, func() bool {
		return qs2.AppliedLSN() == 3 && qs2.LastApplyError() == nil
	}, "record 3 applies after reopen")
	require.Equal(t, int64(3), qs2.GroupStats().BacklogSize)
	require.False(t, f2.ApplyDiverged())
}
